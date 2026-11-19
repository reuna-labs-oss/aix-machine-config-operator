package svcproxy

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/reuna-labs/aix-machine-config-operator/pkg/aix"
	"github.com/reuna-labs/aix-machine-config-operator/pkg/internal/testpki"
	"github.com/reuna-labs/aix-machine-config-operator/pkg/svcgw"
)

// fakeIfconfig emulates `ifconfig lo0 [alias|delete]` on a set of addresses.
type fakeIfconfig struct {
	mu      sync.Mutex
	addrs   map[netip.Addr]bool
	calls   []string
	failAdd map[string]bool
}

func newFakeIfconfig(addrs ...string) *fakeIfconfig {
	f := &fakeIfconfig{addrs: map[netip.Addr]bool{}, failAdd: map[string]bool{}}
	for _, a := range addrs {
		f.addrs[netip.MustParseAddr(a)] = true
	}
	return f
}

func (f *fakeIfconfig) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return f.RunWithInput(ctx, nil, name, args...)
}

func (f *fakeIfconfig) RunWithInput(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := strings.Join(append([]string{name}, args...), " ")
	if name != aix.CmdIfconfig || len(args) == 0 || args[0] != "lo0" {
		return nil, fmt.Errorf("unexpected command %q", cmd)
	}
	if len(args) == 1 {
		var b strings.Builder
		b.WriteString("lo0: flags=e08084b,c0<UP,BROADCAST,LOOPBACK,RUNNING,SIMPLEX,MULTICAST,GROUPRT,64BIT,LARGESEND,CHAIN>\n")
		var sorted []netip.Addr
		for a := range f.addrs {
			sorted = append(sorted, a)
		}
		slices.SortFunc(sorted, netip.Addr.Compare)
		for _, a := range sorted {
			fmt.Fprintf(&b, "\tinet %s netmask 0xffffffff\n", a)
		}
		b.WriteString("\tinet6 ::1%1/128\n\t tcp_sendspace 131072 tcp_recvspace 131072 rfc1323 1\n")
		return []byte(b.String()), nil
	}
	f.calls = append(f.calls, cmd)
	ip, err := netip.ParseAddr(args[2])
	if err != nil {
		return nil, err
	}
	switch {
	case args[1] == "alias" && slices.Equal(args[3:], []string{"netmask", "255.255.255.255"}):
		if f.failAdd[args[2]] {
			return []byte("0821-510 ifconfig: error calling entry point"), errors.New("exit status 1")
		}
		f.addrs[ip] = true
	case args[1] == "delete" && len(args) == 3:
		if !f.addrs[ip] {
			return nil, errors.New("exit status 1")
		}
		delete(f.addrs, ip)
	default:
		return nil, fmt.Errorf("unexpected command %q", cmd)
	}
	return nil, nil
}

func (f *fakeIfconfig) has(a string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.addrs[netip.MustParseAddr(a)]
}

func (f *fakeIfconfig) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func readState(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var st struct{ Aliases []string }
	require.NoError(t, json.Unmarshal(data, &st))
	return st.Aliases
}

func writeState(t *testing.T, path string, aliases ...string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	data, _ := json.Marshal(map[string][]string{"aliases": aliases})
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

func addrs(s ...string) []netip.Addr {
	out := make([]netip.Addr, len(s))
	for i, a := range s {
		out[i] = netip.MustParseAddr(a)
	}
	return out
}

func TestAliasSync(t *testing.T) {
	ctx := context.Background()
	state := filepath.Join(t.TempDir(), "var/lib/amco/service-proxy-aliases.json")
	// lo0 has: loopback; an address someone else configured (.7.7) that is
	// also a desired ClusterIP; one we added before a crash (.9.9, stale);
	// one we added that is still wanted (.0.10).
	ifc := newFakeIfconfig("127.0.0.1", "172.30.7.7", "172.30.9.9", "172.30.0.10", "172.30.8.8")
	// .5.5 is in the state file but gone from lo0 (a reboot).
	writeState(t, state, "172.30.9.9", "172.30.0.10", "172.30.5.5")
	m := &AliasManager{Runner: ifc, StateFile: state}

	ready, err := m.Sync(ctx, addrs("172.30.0.10", "172.30.7.7", "172.30.5.5", "172.30.0.1"))
	require.NoError(t, err)
	assert.Equal(t, map[netip.Addr]bool{
		netip.MustParseAddr("172.30.0.10"): true, netip.MustParseAddr("172.30.7.7"): true,
		netip.MustParseAddr("172.30.5.5"): true, netip.MustParseAddr("172.30.0.1"): true,
	}, ready)
	assert.ElementsMatch(t, []string{
		"/usr/sbin/ifconfig lo0 delete 172.30.9.9",
		"/usr/sbin/ifconfig lo0 alias 172.30.5.5 netmask 255.255.255.255",
		"/usr/sbin/ifconfig lo0 alias 172.30.0.1 netmask 255.255.255.255",
	}, ifc.commands())
	assert.Equal(t, []string{"172.30.0.1", "172.30.0.10", "172.30.5.5"}, readState(t, state),
		"the address someone else configured is not recorded")
	assert.True(t, ifc.has("172.30.8.8"), "an unrelated lo0 address is left alone")

	// Nothing desired: only our aliases go.
	_, err = m.Sync(ctx, nil)
	require.NoError(t, err)
	for _, a := range []string{"172.30.0.1", "172.30.0.10", "172.30.5.5"} {
		assert.False(t, ifc.has(a), a)
	}
	for _, a := range []string{"127.0.0.1", "172.30.7.7", "172.30.8.8"} {
		assert.True(t, ifc.has(a), "%s was not ours", a)
	}
	assert.Empty(t, readState(t, state))
}

func TestAliasAddFailure(t *testing.T) {
	ifc := newFakeIfconfig("127.0.0.1")
	ifc.failAdd["172.30.0.10"] = true
	state := filepath.Join(t.TempDir(), "aliases.json")
	m := &AliasManager{Runner: ifc, StateFile: state}
	ready, err := m.Sync(context.Background(), addrs("172.30.0.10", "172.30.0.11"))
	assert.ErrorContains(t, err, "172.30.0.10")
	assert.Equal(t, map[netip.Addr]bool{netip.MustParseAddr("172.30.0.11"): true}, ready)
	assert.Equal(t, []string{"172.30.0.11"}, readState(t, state))
}

func TestParseIfconfigInet(t *testing.T) {
	out := []byte(`lo0: flags=e08084b,c0<UP,BROADCAST,LOOPBACK,RUNNING,SIMPLEX,MULTICAST,GROUPRT,64BIT,LARGESEND,CHAIN>
	inet 127.0.0.1 netmask 0xff000000 broadcast 127.255.255.255
	inet 172.30.0.10 netmask 0xffffffff
	inet6 ::1%1/128
	 tcp_sendspace 131072 tcp_recvspace 131072 rfc1323 1
`)
	got, err := aix.ParseIfconfigInet(out)
	require.NoError(t, err)
	assert.Equal(t, addrs("127.0.0.1", "172.30.0.10"), got)
	_, err = aix.ParseIfconfigInet([]byte("\tinet bogus netmask 0\n"))
	assert.Error(t, err)
}

func svc(ns, name, typ, clusterIP string, ports ...corev1.ServicePort) *corev1.Service {
	s := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec:       corev1.ServiceSpec{Type: corev1.ServiceType(typ), ClusterIP: clusterIP, Ports: ports},
	}
	if clusterIP != "" {
		s.Spec.ClusterIPs = []string{clusterIP}
	}
	return s
}

func port(name string, proto corev1.Protocol, p int32) corev1.ServicePort {
	return corev1.ServicePort{Name: name, Protocol: proto, Port: p}
}

func TestDesiredListeners(t *testing.T) {
	dual := svc("default", "dual", "ClusterIP", "172.30.3.3", port("http", corev1.ProtocolTCP, 80))
	dual.Spec.ClusterIPs = []string{"172.30.3.3", "fd02::3"}
	got := DesiredListeners([]*corev1.Service{
		svc("openshift-dns", "dns-default", "ClusterIP", "172.30.0.10",
			port("dns", corev1.ProtocolUDP, 53), port("dns-tcp", corev1.ProtocolTCP, 53), port("metrics", corev1.ProtocolTCP, 9154)),
		svc("default", "kubernetes", "ClusterIP", "172.30.0.1", port("https", "", 443)),
		svc("default", "headless", "ClusterIP", "None", port("x", corev1.ProtocolTCP, 1)),
		svc("default", "ext", "ExternalName", "", port("x", corev1.ProtocolTCP, 2)),
		svc("default", "syslog", "NodePort", "172.30.4.4", port("udp", corev1.ProtocolUDP, 514), port("sctp", corev1.ProtocolSCTP, 9)),
		dual,
	}, DefaultDNSService)
	keys := map[string]string{}
	for k, v := range got {
		keys[k.String()] = v
	}
	assert.Equal(t, map[string]string{
		"172.30.0.10:53/udp-dns": "openshift-dns/dns-default",
		"172.30.0.10:53/tcp":     "openshift-dns/dns-default",
		"172.30.0.10:9154/tcp":   "openshift-dns/dns-default",
		"172.30.0.1:443/tcp":     "default/kubernetes",
		"172.30.3.3:80/tcp":      "default/dual",
	}, keys)
}

func node(name, os string, ready bool, ips ...string) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{svcgw.OSLabel: os}}}
	st := corev1.ConditionFalse
	if ready {
		st = corev1.ConditionTrue
	}
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: st}}
	for _, ip := range ips {
		n.Status.Addresses = append(n.Status.Addresses, corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: ip})
	}
	n.Status.Addresses = append(n.Status.Addresses, corev1.NodeAddress{Type: corev1.NodeExternalIP, Address: "203.0.113.1"})
	return n
}

func TestGatewayEndpoints(t *testing.T) {
	gw := svc(svcgw.DefaultNamespace, svcgw.ServiceName, "NodePort", "172.30.1.1", port("tls", corev1.ProtocolTCP, 443))
	gw.Spec.Ports[0].NodePort = 31443
	got := GatewayEndpoints(gw, []*corev1.Node{
		node("master-1", "linux", true, "10.0.0.11"),
		node("worker-0", "linux", true, "fd00::20", "10.0.0.20"),
		node("worker-6", "linux", true, "fd00::26"),
		node("worker-1", "linux", false, "10.0.0.21"),
		node("aix-1", "aix", true, "10.0.0.30"),
		node("noip", "linux", true),
	})
	assert.Equal(t, []string{"10.0.0.11:31443", "10.0.0.20:31443", "[fd00::26]:31443"}, got)
	gw.Spec.Ports[0].NodePort = 0
	assert.Empty(t, GatewayEndpoints(gw, []*corev1.Node{node("a", "linux", true, "10.0.0.1")}))
	assert.Empty(t, GatewayEndpoints(nil, nil))
}

func TestParseNamespacedName(t *testing.T) {
	n, err := ParseNamespacedName("openshift-dns/dns-default")
	require.NoError(t, err)
	assert.Equal(t, types.NamespacedName{Namespace: "openshift-dns", Name: "dns-default"}, n)
	for _, bad := range []string{"", "x", "/x", "x/", "a/b/c"} {
		_, err := ParseNamespacedName(bad)
		assert.Error(t, err, bad)
	}
}

// listenMap redirects the proxy's listeners for ClusterIPs to 127.0.0.1
// ports and records where each went.
type listenMap struct {
	mu   sync.Mutex
	addr map[string]string
}

func (l *listenMap) get(k string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.addr[k]
}

func (l *listenMap) listen(network, address string) (net.Listener, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err == nil {
		l.mu.Lock()
		l.addr[address+"/tcp"] = ln.Addr().String()
		l.mu.Unlock()
	}
	return ln, err
}

func (l *listenMap) listenPacket(network, address string) (net.PacketConn, error) {
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err == nil {
		l.mu.Lock()
		l.addr[address+"/udp"] = pc.LocalAddr().String()
		l.mu.Unlock()
	}
	return pc, err
}

// TestProxyEndToEnd runs the proxy against a fake API server and a real
// gateway over loopback: TCP to a ClusterIP, UDP DNS, alias reconciliation
// and Service removal.
func TestProxyEndToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Backends behind the "Service network".
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	dnsLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer dnsLn.Close()
	go func() {
		for {
			c, err := dnsLn.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				for {
					q, err := svcgw.ReadTCPMessage(c)
					if err != nil {
						return
					}
					r := append([]byte(nil), q...)
					r[2] |= 0x80
					if svcgw.WriteTCPMessage(c, r) != nil {
						return
					}
				}
			}()
		}
	}()
	backends := map[string]string{"172.30.5.5:80": echo.Addr().String(), "172.30.0.10:53": dnsLn.Addr().String()}

	// The gateway.
	clientCA, serviceCA := testpki.NewCA(t, "client-ca"), testpki.NewCA(t, "service-ca")
	serving := serviceCA.Server(t, svcgw.ServerName)
	allow, _ := svcgw.ParseAllowlist([]string{"172.30.0.0/16"})
	gwLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	gwPort := gwLn.Addr().(*net.TCPAddr).Port
	srv := &svcgw.Server{
		Certificate:  func() (*tls.Certificate, error) { return &serving.TLS, nil },
		ClientCAs:    clientCA.Pool,
		Nodes:        nodesFunc(func(n string) bool { return n == "aix1" }),
		Destinations: func() svcgw.Allowlist { return allow },
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			real, ok := backends[addr]
			if !ok {
				return nil, errors.New("connection refused")
			}
			return (&net.Dialer{}).DialContext(ctx, network, real)
		},
	}
	gwDone := make(chan struct{})
	go func() { _ = srv.Serve(ctx, gwLn); close(gwDone) }()

	// The cluster as the AIX node sees it.
	gwSvc := svc(svcgw.DefaultNamespace, svcgw.ServiceName, "NodePort", "172.30.1.1", port("tls", corev1.ProtocolTCP, 443))
	gwSvc.Spec.Ports[0].NodePort = int32(gwPort)
	kube := fake.NewSimpleClientset(
		gwSvc,
		svc("openshift-dns", "dns-default", "ClusterIP", "172.30.0.10",
			port("dns", corev1.ProtocolUDP, 53), port("dns-tcp", corev1.ProtocolTCP, 53)),
		svc("default", "web", "ClusterIP", "172.30.5.5", port("http", corev1.ProtocolTCP, 80)),
		svc("default", "headless", "ClusterIP", "None", port("x", corev1.ProtocolTCP, 1)),
		node("worker-0", "linux", true, "127.0.0.1"),
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: svcgw.DefaultNamespace, Name: DefaultServiceCAConfigMap},
			Data:       map[string]string{"service-ca.crt": string(serviceCA.PEM)},
		},
	)
	dir := t.TempDir()
	certFile := filepath.Join(dir, "kubelet-client-current.pem")
	require.NoError(t, os.WriteFile(certFile, clientCA.Client(t, "system:node:aix1", "system:nodes").Combined(), 0o600))
	state := filepath.Join(dir, "aliases.json")
	writeState(t, state, "172.30.9.9") // left over from a previous run
	ifc := newFakeIfconfig("127.0.0.1", "172.30.9.9", "172.30.7.7")
	lm := &listenMap{addr: map[string]string{}}

	p := &Proxy{
		Kube:               kube,
		Namespace:          svcgw.DefaultNamespace,
		GatewayService:     svcgw.ServiceName,
		ServiceCAConfigMap: DefaultServiceCAConfigMap,
		DNSService:         DefaultDNSService,
		ClientCertFile:     certFile,
		Aliases:            &AliasManager{Runner: ifc, StateFile: state},
		Resync:             50 * time.Millisecond,
		Listen:             lm.listen,
		ListenPacket:       lm.listenPacket,
	}
	done := make(chan error)
	go func() { done <- p.Run(ctx) }()

	require.Eventually(t, func() bool {
		return lm.get("172.30.5.5:80/tcp") != "" && lm.get("172.30.0.10:53/udp") != ""
	}, 5*time.Second, 10*time.Millisecond, "listeners for the ClusterIPs")
	assert.True(t, ifc.has("172.30.5.5"))
	assert.True(t, ifc.has("172.30.0.10"))
	assert.False(t, ifc.has("172.30.9.9"), "stale alias from a previous run removed")
	assert.True(t, ifc.has("172.30.7.7"), "foreign address untouched")

	// TCP through the tunnel. The service CA loads asynchronously, so the
	// first attempts may be refused.
	require.Eventually(t, func() bool {
		c, err := net.Dial("tcp", lm.get("172.30.5.5:80/tcp"))
		if err != nil {
			return false
		}
		defer c.Close()
		if _, err := c.Write([]byte("hello")); err != nil {
			return false
		}
		_ = c.(*net.TCPConn).CloseWrite()
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		got, _ := io.ReadAll(c)
		return string(got) == "hello"
	}, 10*time.Second, 50*time.Millisecond, "echo through proxy and gateway")

	// UDP DNS relayed over TCP.
	uc, err := net.Dial("udp", lm.get("172.30.0.10:53/udp"))
	require.NoError(t, err)
	defer uc.Close()
	q := make([]byte, 12)
	binary.BigEndian.PutUint16(q, 0x4242)
	q = append(q, 0)
	_, err = uc.Write(q)
	require.NoError(t, err)
	_ = uc.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 512)
	n, err := uc.Read(buf)
	require.NoError(t, err)
	assert.Equal(t, []byte{0x42, 0x42, 0x80}, buf[:3])
	assert.Equal(t, len(q), n)

	// A deleted Service loses its listener and alias.
	require.NoError(t, kube.CoreV1().Services("default").Delete(ctx, "web", metav1.DeleteOptions{}))
	require.Eventually(t, func() bool { return !ifc.has("172.30.5.5") }, 5*time.Second, 10*time.Millisecond)
	_, err = net.DialTimeout("tcp", lm.get("172.30.5.5:80/tcp"), time.Second)
	assert.Error(t, err, "listener closed")
	assert.Equal(t, []string{"172.30.0.10", "172.30.1.1"}, readState(t, state))

	cancel()
	require.NoError(t, <-done)
	<-gwDone
	assert.True(t, ifc.has("172.30.0.10"), "aliases survive a restart of the proxy")
	require.NoError(t, Cleanup(context.Background(), p.Aliases))
	assert.False(t, ifc.has("172.30.0.10"))
	assert.True(t, ifc.has("172.30.7.7"))
}

type nodesFunc func(string) bool

func (f nodesFunc) AuthorizeNode(n string) error {
	if !f(n) {
		return fmt.Errorf("node %q refused", n)
	}
	return nil
}
