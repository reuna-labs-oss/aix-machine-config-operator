// Command aix-service-gateway runs on Linux nodes and gives AIX nodes, which
// have no kube-proxy, a way into the cluster's ClusterIP Services. AIX nodes
// connect with their kubelet client certificate over TLS and ask for one
// destination inside the Service network per connection; see
// docs/service-gateway.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	configclient "github.com/openshift/client-go/config/clientset/versioned"
	configinformers "github.com/openshift/client-go/config/informers/externalversions"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"

	"github.com/reuna-labs/aix-machine-config-operator/pkg/svcgw"
	"github.com/reuna-labs/aix-machine-config-operator/pkg/version"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		klog.Error(err)
		klog.Flush()
		os.Exit(1)
	}
	klog.Flush()
}

func run(args []string) error {
	fs := flag.NewFlagSet("aix-service-gateway", flag.ExitOnError)
	klog.InitFlags(fs)
	kubeconfig := fs.String("kubeconfig", "", "kubeconfig file (default: in-cluster)")
	listen := fs.String("listen", ":8443", "TLS listen address for AIX nodes")
	healthListen := fs.String("health-listen", ":8081", "HTTP listen address for /healthz and /livez")
	certFile := fs.String("tls-cert", "/etc/aix-service-gateway/tls/tls.crt", "serving certificate (from the service CA)")
	keyFile := fs.String("tls-key", "/etc/aix-service-gateway/tls/tls.key", "serving key")
	serviceNetwork := fs.String("service-network", "", "comma-separated destination CIDRs (default: config.openshift.io Network cluster .spec.serviceNetwork)")
	maxPerNode := fs.Int("max-conns-per-node", 512, "concurrent connections allowed per AIX node (0: unlimited)")
	dialTimeout := fs.Duration("dial-timeout", 10*time.Second, "timeout connecting to a destination")
	idleTimeout := fs.Duration("idle-timeout", time.Hour, "close connections idle in both directions for this long (0: never)")
	handshakeTimeout := fs.Duration("handshake-timeout", 10*time.Second, "timeout for the TLS handshake and the request line")
	showVersion := fs.Bool("version", false, "print the version and exit")
	_ = fs.Parse(args)
	if *showVersion {
		fmt.Println(version.Version)
		return nil
	}

	restCfg, err := loadConfig(*kubeconfig)
	if err != nil {
		return err
	}
	restCfg.UserAgent = "aix-service-gateway/" + version.Version
	kube, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	klog.Infof("aix-service-gateway %s starting", version.Version)

	var clientCA svcgw.CABundle
	caSynced, err := svcgw.WatchConfigMapCA(ctx, kube, svcgw.ClientCANamespace, svcgw.ClientCAConfigMap, svcgw.ClientCAKey, &clientCA)
	if err != nil {
		return err
	}
	nodes := svcgw.WatchAIXNodes(ctx, kube)

	var dests atomic.Pointer[svcgw.Allowlist]
	if *serviceNetwork != "" {
		a, err := svcgw.ParseAllowlist(strings.Split(*serviceNetwork, ","))
		if err != nil {
			return err
		}
		dests.Store(&a)
	} else {
		cfgClient, err := configclient.NewForConfig(restCfg)
		if err != nil {
			return err
		}
		if err := watchServiceNetwork(ctx, cfgClient, &dests); err != nil {
			return err
		}
	}
	destinations := func() svcgw.Allowlist {
		if a := dests.Load(); a != nil {
			return *a
		}
		return nil
	}

	certs := &svcgw.KeyPairReloader{CertFile: *certFile, KeyFile: *keyFile}
	srv := &svcgw.Server{
		Certificate:      certs.Get,
		ClientCAs:        clientCA.Pool,
		Nodes:            nodes,
		Destinations:     destinations,
		MaxConnsPerNode:  *maxPerNode,
		HandshakeTimeout: *handshakeTimeout,
		DialTimeout:      *dialTimeout,
		IdleTimeout:      *idleTimeout,
	}

	ready := func() error {
		switch {
		case !caSynced() || clientCA.Pool() == nil:
			return errors.New("client CA bundle not loaded")
		case !nodes.HasSynced():
			return errors.New("node cache not synced")
		case len(destinations()) == 0:
			return errors.New("service network not known")
		}
		_, err := certs.Get()
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/livez", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		if err := ready(); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	health := &http.Server{Addr: *healthListen, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := health.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			klog.Errorf("health server: %v", err)
			cancel()
		}
	}()
	defer health.Close()

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	klog.Infof("aix-service-gateway listening on %s", ln.Addr())
	return srv.Serve(ctx, ln)
}

// watchServiceNetwork keeps dests set to the cluster Network's Service
// network.
func watchServiceNetwork(ctx context.Context, c configclient.Interface, dests *atomic.Pointer[svcgw.Allowlist]) error {
	f := configinformers.NewSharedInformerFactoryWithOptions(c, 0,
		configinformers.WithTweakListOptions(func(o *metav1.ListOptions) {
			o.FieldSelector = fields.OneTermEqualSelector("metadata.name", "cluster").String()
		}))
	inf := f.Config().V1().Networks().Informer()
	load := func(obj interface{}) {
		n, ok := obj.(*configv1.Network)
		if !ok || n.Name != "cluster" {
			return
		}
		cidrs := n.Spec.ServiceNetwork
		if len(cidrs) == 0 {
			cidrs = n.Status.ServiceNetwork
		}
		a, err := svcgw.ParseAllowlist(cidrs)
		if err != nil || len(a) == 0 {
			klog.Errorf("network.config.openshift.io/cluster service network %v: %v (keeping %v)", cidrs, err, dests.Load())
			return
		}
		if old := dests.Load(); old == nil || old.String() != a.String() {
			klog.Infof("service network: %s", a)
		}
		dests.Store(&a)
	}
	if _, err := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    load,
		UpdateFunc: func(_, o interface{}) { load(o) },
	}); err != nil {
		return err
	}
	f.Start(ctx.Done())
	return nil
}

func loadConfig(kubeconfig string) (*rest.Config, error) {
	if kubeconfig != "" {
		return clientcmd.BuildConfigFromFlags("", kubeconfig)
	}
	return rest.InClusterConfig()
}
