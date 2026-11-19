package main

import (
	"context"
	"flag"
	"fmt"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"

	"github.com/reuna-labs/aix-machine-config-operator/pkg/aix"
	"github.com/reuna-labs/aix-machine-config-operator/pkg/svcgw"
	"github.com/reuna-labs/aix-machine-config-operator/pkg/svcproxy"
	"github.com/reuna-labs/aix-machine-config-operator/pkg/version"
)

// proxy runs the AIX service proxy (the SRC subsystem aix-service-proxy; see
// hack/aix/install-service-proxy.sh and docs/service-gateway.md).
func proxy(args []string) error {
	fs := flag.NewFlagSet("proxy", flag.ExitOnError)
	klog.InitFlags(fs)
	kubeconfig := fs.String("kubeconfig", "/etc/amco/kubeconfig", "kubeconfig of the amco-agent service account")
	namespace := fs.String("namespace", svcgw.DefaultNamespace, "namespace of the gateway Service and the service CA ConfigMap")
	gatewayService := fs.String("gateway-service", svcgw.ServiceName, "the gateway's NodePort Service")
	gateways := fs.String("gateway", "", "comma-separated gateway host:port list, overriding discovery from the Service and Linux nodes")
	caConfigMap := fs.String("service-ca-configmap", svcproxy.DefaultServiceCAConfigMap, "ConfigMap holding service-ca.crt, which signs the gateway's certificate")
	dnsService := fs.String("dns-service", svcproxy.DefaultDNSService.String(), "namespace/name of the cluster DNS Service, whose UDP ports are relayed")
	clientCert := fs.String("client-cert", "/var/lib/kubelet/pki/kubelet-client-current.pem", "combined PEM certificate and key to authenticate to the gateway (the kubelet client certificate)")
	stateFile := fs.String("state-file", "/var/lib/amco/service-proxy-aliases.json", "records the lo0 aliases this proxy added")
	noAliases := fs.Bool("no-aliases", false, "do not manage lo0 aliases (the ClusterIPs must already be local addresses)")
	cleanup := fs.Bool("cleanup", false, "remove every lo0 alias this proxy added, then exit (uninstall)")
	resync := fs.Duration("resync", 30*time.Second, "how often to reconcile listeners and aliases")
	idle := fs.Duration("idle-timeout", time.Hour, "close proxied connections idle in both directions for this long")
	hostsFile := fs.String("hosts-file", "/etc/hosts", "hosts file to publish the internal registry's ClusterIP in, as node-resolver does on RHCOS (\"\" to disable)")
	_ = fs.Parse(args)

	var aliases *svcproxy.AliasManager
	if !*noAliases {
		if runtime.GOOS != "aix" {
			return fmt.Errorf("managing lo0 aliases needs AIX ifconfig; use --no-aliases on %s", runtime.GOOS)
		}
		aliases = &svcproxy.AliasManager{Runner: aix.ExecRunner{}, StateFile: *stateFile}
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if *cleanup {
		if aliases == nil {
			return fmt.Errorf("--cleanup and --no-aliases are exclusive")
		}
		if *hostsFile != "" {
			if _, err := svcproxy.SyncHosts(*hostsFile, nil); err != nil {
				klog.Warningf("removing the managed block from %s: %v", *hostsFile, err)
			}
		}
		return svcproxy.Cleanup(ctx, aliases)
	}

	dns, err := svcproxy.ParseNamespacedName(*dnsService)
	if err != nil {
		return err
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", *kubeconfig)
	if err != nil {
		return fmt.Errorf("loading %s: %w", *kubeconfig, err)
	}
	cfg.UserAgent = "amco-agent-proxy/" + version.Version
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	var static []string
	for _, g := range strings.Split(*gateways, ",") {
		if g = strings.TrimSpace(g); g != "" {
			static = append(static, g)
		}
	}
	klog.Infof("aix-service-proxy %s starting", version.Version)
	p := &svcproxy.Proxy{
		Kube:               kube,
		Namespace:          *namespace,
		GatewayService:     *gatewayService,
		ServiceCAConfigMap: *caConfigMap,
		DNSService:         dns,
		ClientCertFile:     *clientCert,
		Aliases:            aliases,
		StaticGateways:     static,
		Resync:             *resync,
		IdleTimeout:        *idle,
		HostsFile:          *hostsFile,
		HostsServices:      svcproxy.DefaultHostsServices,
	}
	return p.Run(ctx)
}
