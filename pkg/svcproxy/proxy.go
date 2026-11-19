// Package svcproxy is the AIX side of the service gateway: it makes the
// cluster's ClusterIP Services reachable from an AIX node, which has no
// kube-proxy. Every ClusterIP is added to lo0 as a /32 alias, the proxy
// listens on each of its TCP ports, and every accepted connection is
// forwarded through the aix-service-gateway (package svcgw). UDP queries to
// the cluster DNS Service are relayed as DNS over TCP.
//
// Headless Services, ExternalName Services, pod IPs, IPv6 ClusterIPs, SCTP and
// UDP other than cluster DNS are not supported.
package svcproxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	"github.com/reuna-labs/aix-machine-config-operator/pkg/svcgw"
)

const (
	// DefaultServiceCAConfigMap is the ConfigMap OpenShift publishes the
	// service CA in, in every namespace.
	DefaultServiceCAConfigMap = "openshift-service-ca.crt"
	serviceCAKey              = "service-ca.crt"
)

// DefaultDNSService is OpenShift's cluster DNS Service.
var DefaultDNSService = types.NamespacedName{Namespace: "openshift-dns", Name: "dns-default"}

// Proxy runs the AIX service proxy.
type Proxy struct {
	Kube kubernetes.Interface
	// Namespace holds the gateway Service and the service CA ConfigMap.
	Namespace string
	// GatewayService is the gateway's NodePort Service.
	GatewayService string
	// ServiceCAConfigMap holds the CA that signs the gateway's certificate.
	ServiceCAConfigMap string
	// DNSService is the Service whose UDP ports are relayed as DNS.
	DNSService types.NamespacedName
	// ClientCertFile is the combined PEM certificate and key the proxy
	// authenticates with (the kubelet client certificate).
	ClientCertFile string
	// Aliases manages lo0; nil leaves lo0 alone (the addresses must exist).
	Aliases *AliasManager
	// StaticGateways overrides gateway discovery (host:port).
	StaticGateways []string
	// Resync is how often listeners and aliases are reconciled regardless of
	// events, which retries failed binds.
	Resync time.Duration
	// IdleTimeout aborts proxied connections idle in both directions.
	IdleTimeout time.Duration
	// DialTimeout bounds connecting to one gateway endpoint.
	DialTimeout time.Duration

	// HostsFile, if set, gets a managed block resolving HostsServices to
	// their ClusterIPs (see hosts.go); "" leaves the hosts file alone.
	HostsFile string
	// HostsServices are the Services published in HostsFile.
	HostsServices []types.NamespacedName
	// ClusterDomain is the cluster's DNS domain (default cluster.local).
	ClusterDomain string

	// Listen and ListenPacket open the local listeners (tests override them).
	Listen       func(network, address string) (net.Listener, error)
	ListenPacket func(network, address string) (net.PacketConn, error)

	ca        svcgw.CABundle
	client    *svcgw.Client
	gateways  atomic.Pointer[[]string]
	services  corelisters.ServiceLister
	nodes     corelisters.NodeLister
	listeners map[listenerKey]func()
	wg        sync.WaitGroup
}

// listenerKey identifies one local listener.
type listenerKey struct {
	Addr netip.AddrPort
	// DNS marks a UDP DNS relay; otherwise a TCP forwarder.
	DNS bool
}

func (k listenerKey) String() string {
	if k.DNS {
		return k.Addr.String() + "/udp-dns"
	}
	return k.Addr.String() + "/tcp"
}

// DesiredListeners returns the listeners the Services need, mapped to the
// Service they serve.
func DesiredListeners(services []*corev1.Service, dns types.NamespacedName) map[listenerKey]string {
	out := map[listenerKey]string{}
	for _, svc := range services {
		if svc.Spec.Type == corev1.ServiceTypeExternalName {
			continue
		}
		name := svc.Namespace + "/" + svc.Name
		isDNS := svc.Namespace == dns.Namespace && svc.Name == dns.Name
		ips := svc.Spec.ClusterIPs
		if len(ips) == 0 && svc.Spec.ClusterIP != "" {
			ips = []string{svc.Spec.ClusterIP}
		}
		for _, s := range ips {
			ip, err := netip.ParseAddr(s)
			if err != nil || !ip.Is4() { // "None" (headless), "", IPv6
				continue
			}
			for _, p := range svc.Spec.Ports {
				ap := netip.AddrPortFrom(ip, uint16(p.Port))
				switch {
				case p.Protocol == corev1.ProtocolTCP || p.Protocol == "":
					out[listenerKey{Addr: ap}] = name
				case p.Protocol == corev1.ProtocolUDP && isDNS:
					out[listenerKey{Addr: ap, DNS: true}] = name
				}
			}
		}
	}
	return out
}

// GatewayEndpoints returns <InternalIP>:<nodePort> for every Ready Linux node.
func GatewayEndpoints(gw *corev1.Service, nodes []*corev1.Node) []string {
	if gw == nil {
		return nil
	}
	var port int32
	for _, p := range gw.Spec.Ports {
		if p.NodePort != 0 && (p.Protocol == corev1.ProtocolTCP || p.Protocol == "") {
			port = p.NodePort
			break
		}
	}
	if port == 0 {
		return nil
	}
	var out []string
	for _, n := range nodes {
		if n.Labels[svcgw.OSLabel] != "linux" || !nodeReady(n) {
			continue
		}
		if ip := internalIP(n); ip.IsValid() {
			out = append(out, netip.AddrPortFrom(ip, uint16(port)).String())
		}
	}
	slices.Sort(out)
	return out
}

func nodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// internalIP returns the node's first IPv4 InternalIP, else its first one.
func internalIP(n *corev1.Node) netip.Addr {
	var first netip.Addr
	for _, a := range n.Status.Addresses {
		if a.Type != corev1.NodeInternalIP {
			continue
		}
		ip, err := netip.ParseAddr(a.Address)
		if err != nil {
			continue
		}
		if ip.Is4() {
			return ip
		}
		if !first.IsValid() {
			first = ip
		}
	}
	return first
}

// Run reconciles until ctx is done. Aliases are left on lo0 when it returns,
// so a restart does not disturb clients; Cleanup removes them.
func (p *Proxy) Run(ctx context.Context) error {
	if p.Listen == nil {
		p.Listen = net.Listen
	}
	if p.ListenPacket == nil {
		p.ListenPacket = net.ListenPacket
	}
	p.Resync = orDefault(p.Resync, 30*time.Second)
	certs := &svcgw.KeyPairReloader{CertFile: p.ClientCertFile, KeyFile: p.ClientCertFile}
	p.client = &svcgw.Client{
		Endpoints: func() []string {
			if len(p.StaticGateways) > 0 {
				return p.StaticGateways
			}
			if eps := p.gateways.Load(); eps != nil {
				return *eps
			}
			return nil
		},
		RootCAs:     p.ca.Pool,
		Certificate: certs.Get,
		DialTimeout: p.DialTimeout,
	}
	p.listeners = map[listenerKey]func(){}
	defer p.closeAll()

	go p.refreshCA(ctx)

	all := informers.NewSharedInformerFactory(p.Kube, 0)
	svcInf := all.Core().V1().Services()
	p.services = svcInf.Lister()
	linux := informers.NewSharedInformerFactoryWithOptions(p.Kube, 0,
		informers.WithTweakListOptions(func(o *metav1.ListOptions) { o.LabelSelector = svcgw.OSLabel + "=linux" }))
	nodeInf := linux.Core().V1().Nodes()
	p.nodes = nodeInf.Lister()

	trigger := make(chan struct{}, 1)
	kick := func(interface{}) {
		select {
		case trigger <- struct{}{}:
		default:
		}
	}
	h := cache.ResourceEventHandlerFuncs{AddFunc: kick, UpdateFunc: func(_, o interface{}) { kick(o) }, DeleteFunc: kick}
	for _, inf := range []cache.SharedIndexInformer{svcInf.Informer(), nodeInf.Informer()} {
		if _, err := inf.AddEventHandler(h); err != nil {
			return err
		}
	}
	all.Start(ctx.Done())
	linux.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), svcInf.Informer().HasSynced, nodeInf.Informer().HasSynced) {
		if ctx.Err() != nil {
			return nil
		}
		return errors.New("service and node informers did not sync")
	}
	klog.Infof("aix-service-proxy: caches synced; reconciling every %s", p.Resync)
	t := time.NewTicker(p.Resync)
	defer t.Stop()
	for {
		if err := p.reconcile(ctx); err != nil {
			klog.Errorf("aix-service-proxy: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-trigger:
		case <-t.C:
		}
	}
}

// Cleanup removes every alias the proxy added (used on uninstall).
func Cleanup(ctx context.Context, m *AliasManager) error {
	_, err := m.Sync(ctx, nil)
	return err
}

func (p *Proxy) refreshCA(ctx context.Context) {
	for {
		wait := 10 * time.Minute
		cm, err := p.Kube.CoreV1().ConfigMaps(p.Namespace).Get(ctx, p.ServiceCAConfigMap, metav1.GetOptions{})
		if err == nil {
			var changed bool
			if changed, err = p.ca.SetPEM([]byte(cm.Data[serviceCAKey])); changed {
				klog.Infof("aix-service-proxy: loaded service CA from %s/%s", p.Namespace, p.ServiceCAConfigMap)
			}
		}
		if err != nil {
			klog.Errorf("aix-service-proxy: loading service CA %s/%s: %v", p.Namespace, p.ServiceCAConfigMap, err)
			if p.ca.Pool() == nil {
				wait = 15 * time.Second
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (p *Proxy) reconcile(ctx context.Context) error {
	if gw, err := p.services.Services(p.Namespace).Get(p.GatewayService); err == nil {
		nodes, _ := p.nodes.List(labels.Everything())
		eps := GatewayEndpoints(gw, nodes)
		if old := p.gateways.Load(); old == nil || !slices.Equal(*old, eps) {
			klog.Infof("aix-service-proxy: gateway endpoints %v", eps)
		}
		p.gateways.Store(&eps)
	} else if len(p.StaticGateways) == 0 {
		klog.Warningf("aix-service-proxy: gateway Service %s/%s: %v", p.Namespace, p.GatewayService, err)
	}

	svcs, err := p.services.List(labels.Everything())
	if err != nil {
		return err
	}
	desired := DesiredListeners(svcs, p.DNSService)

	// Close listeners that are no longer wanted before removing addresses.
	for k, stop := range p.listeners {
		if _, ok := desired[k]; !ok {
			stop()
			delete(p.listeners, k)
			klog.V(2).Infof("aix-service-proxy: stopped listening on %s", k)
		}
	}

	ipSet := map[netip.Addr]bool{}
	for k := range desired {
		ipSet[k.Addr.Addr()] = true
	}
	ips := make([]netip.Addr, 0, len(ipSet))
	for ip := range ipSet {
		ips = append(ips, ip)
	}
	slices.SortFunc(ips, netip.Addr.Compare)
	ready := ipSet
	var errs []error
	if p.Aliases != nil {
		ready, err = p.Aliases.Sync(ctx, ips)
		if err != nil {
			errs = append(errs, err)
		}
	}

	for k, svc := range desired {
		if _, ok := p.listeners[k]; ok || !ready[k.Addr.Addr()] {
			continue
		}
		stop, err := p.start(ctx, k)
		if err != nil {
			errs = append(errs, fmt.Errorf("listening on %s for %s: %w", k, svc, err))
			continue
		}
		p.listeners[k] = stop
		klog.V(2).Infof("aix-service-proxy: listening on %s for %s", k, svc)
	}
	if p.HostsFile != "" {
		var hs []*corev1.Service
		for _, n := range p.HostsServices {
			if s, err := p.services.Services(n.Namespace).Get(n.Name); err == nil {
				hs = append(hs, s)
			}
		}
		domain := p.ClusterDomain
		if domain == "" {
			domain = "cluster.local"
		}
		if changed, err := SyncHosts(p.HostsFile, HostsLines(hs, domain)); err != nil {
			errs = append(errs, fmt.Errorf("updating %s: %w", p.HostsFile, err))
		} else if changed {
			klog.Infof("aix-service-proxy: updated %s", p.HostsFile)
		}
	}
	return errors.Join(errs...)
}

func (p *Proxy) start(ctx context.Context, k listenerKey) (func(), error) {
	addr := k.Addr.String()
	if k.DNS {
		pc, err := p.ListenPacket("udp4", addr)
		if err != nil {
			return nil, err
		}
		tcpDest := k.Addr
		pool := &svcgw.TunnelPool{Dial: func(ctx context.Context) (net.Conn, error) { return p.client.Dial(ctx, tcpDest) }}
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			_ = svcgw.ServeDNSUDP(ctx, pc, pool, 5*time.Second, 128)
			pool.Close()
		}()
		return func() { _ = pc.Close() }, nil
	}
	ln, err := p.Listen("tcp4", addr)
	if err != nil {
		return nil, err
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		p.accept(ctx, ln, k.Addr)
	}()
	return func() { _ = ln.Close() }, nil
}

func (p *Proxy) accept(ctx context.Context, ln net.Listener, dest netip.AddrPort) {
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			klog.Warningf("aix-service-proxy: accept on %s: %v", dest, err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		go p.forward(ctx, c, dest)
	}
}

func (p *Proxy) forward(ctx context.Context, local net.Conn, dest netip.AddrPort) {
	defer local.Close()
	start := time.Now()
	remote, err := p.client.Dial(ctx, dest)
	if err != nil {
		klog.V(2).Infof("aix-service-proxy: %s → %s: %v", local.RemoteAddr(), dest, err)
		return
	}
	defer remote.Close()
	sent, received, err := svcgw.Splice(local, remote, orDefault(p.IdleTimeout, time.Hour))
	klog.V(4).Infof("aix-service-proxy: %s → %s sent=%d received=%d duration=%s err=%v",
		local.RemoteAddr(), dest, sent, received, time.Since(start).Round(time.Millisecond), err)
}

func (p *Proxy) closeAll() {
	for k, stop := range p.listeners {
		stop()
		delete(p.listeners, k)
	}
	p.wg.Wait()
}

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// ParseNamespacedName parses "namespace/name".
func ParseNamespacedName(s string) (types.NamespacedName, error) {
	ns, name, ok := strings.Cut(s, "/")
	if !ok || ns == "" || name == "" || strings.Contains(name, "/") {
		return types.NamespacedName{}, fmt.Errorf("%q is not namespace/name", s)
	}
	return types.NamespacedName{Namespace: ns, Name: name}, nil
}
