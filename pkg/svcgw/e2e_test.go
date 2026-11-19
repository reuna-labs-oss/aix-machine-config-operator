package svcgw

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/reuna-labs/aix-machine-config-operator/pkg/internal/testpki"
)

type fakeNodes map[string]bool

func (f fakeNodes) AuthorizeNode(name string) error {
	if !f[name] {
		return fmt.Errorf("node %q is not an AIX node", name)
	}
	return nil
}

// echoServer copies input back and half-closes when the input ends.
func echoServer(t *testing.T) netip.AddrPort {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
				_ = c.(*net.TCPConn).CloseWrite()
				// Hold the connection open so the test sees the half-close,
				// not a full close.
				time.Sleep(100 * time.Millisecond)
			}()
		}
	}()
	return netip.MustParseAddrPort(ln.Addr().String())
}

type gateway struct {
	addr      string
	clientCA  *testpki.CA
	serviceCA *testpki.CA
	srv       *Server
}

func startGateway(t *testing.T, mutate func(*Server)) *gateway {
	t.Helper()
	g := &gateway{clientCA: testpki.NewCA(t, "kube-apiserver client CA"), serviceCA: testpki.NewCA(t, "openshift-service-serving-signer")}
	serving := g.serviceCA.Server(t, ServerName, ServerName+".cluster.local")
	allow, err := ParseAllowlist([]string{"127.0.0.0/8"})
	require.NoError(t, err)
	var cas CABundle
	_, err = cas.SetPEM(g.clientCA.PEM)
	require.NoError(t, err)
	g.srv = &Server{
		Certificate:      func() (*tls.Certificate, error) { return &serving.TLS, nil },
		ClientCAs:        cas.Pool,
		Nodes:            fakeNodes{"aix1": true, "aix2": true},
		Destinations:     func() Allowlist { return allow },
		HandshakeTimeout: 2 * time.Second,
		DialTimeout:      2 * time.Second,
		IdleTimeout:      5 * time.Second,
	}
	if mutate != nil {
		mutate(g.srv)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	g.addr = ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = g.srv.Serve(ctx, ln); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return g
}

func (g *gateway) client(cert testpki.KeyPair, roots *x509.CertPool, endpoints ...string) *Client {
	if len(endpoints) == 0 {
		endpoints = []string{g.addr}
	}
	return &Client{
		Endpoints:   func() []string { return endpoints },
		RootCAs:     func() *x509.CertPool { return roots },
		Certificate: func() (*tls.Certificate, error) { return &cert.TLS, nil },
		DialTimeout: 2 * time.Second,
	}
}

func roundTrip(t *testing.T, conn net.Conn, msg string) string {
	t.Helper()
	_, err := io.WriteString(conn, msg)
	require.NoError(t, err)
	require.NoError(t, conn.(*tls.Conn).CloseWrite())
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, err := io.ReadAll(conn)
	require.NoError(t, err)
	return string(got)
}

func TestGatewayEndToEnd(t *testing.T) {
	echo := echoServer(t)
	g := startGateway(t, nil)
	node := g.clientCA.Client(t, "system:node:aix1", "system:nodes")
	c := g.client(node, g.serviceCA.Pool())

	conn, err := c.Dial(context.Background(), echo)
	require.NoError(t, err)
	defer conn.Close()
	payload := strings.Repeat("0123456789", 20000) // several TLS records
	assert.Equal(t, payload, roundTrip(t, conn, payload), "echo across the half-close")
}

func TestGatewayRefusals(t *testing.T) {
	echo := echoServer(t)
	g := startGateway(t, nil)
	ctx := context.Background()
	rejected := func(t *testing.T, c *Client, dest netip.AddrPort, reason string) {
		t.Helper()
		_, err := c.Dial(ctx, dest)
		var rej *RejectedError
		require.ErrorAs(t, err, &rej)
		assert.Contains(t, rej.Reason, reason)
	}
	aix1 := g.clientCA.Client(t, "system:node:aix1", "system:nodes")

	t.Run("destination outside the service network", func(t *testing.T) {
		rejected(t, g.client(aix1, g.serviceCA.Pool()), netip.MustParseAddrPort("10.0.0.1:443"), "outside the service network")
	})
	t.Run("node that is not an AIX node", func(t *testing.T) {
		linux := g.clientCA.Client(t, "system:node:worker-0", "system:nodes")
		rejected(t, g.client(linux, g.serviceCA.Pool()), echo, "unauthorized")
	})
	t.Run("certificate without the nodes group", func(t *testing.T) {
		c := g.clientCA.Client(t, "system:node:aix1", "system:authenticated")
		rejected(t, g.client(c, g.serviceCA.Pool()), echo, "unauthorized")
	})
	t.Run("user certificate", func(t *testing.T) {
		c := g.clientCA.Client(t, "system:admin", "system:masters")
		rejected(t, g.client(c, g.serviceCA.Pool()), echo, "unauthorized")
	})
	t.Run("certificate from another CA", func(t *testing.T) {
		other := testpki.NewCA(t, "attacker")
		c := other.Client(t, "system:node:aix1", "system:nodes")
		_, err := g.client(c, g.serviceCA.Pool()).Dial(ctx, echo)
		require.Error(t, err)
		var rej *RejectedError
		assert.NotErrorAs(t, err, &rej, "the TLS handshake fails; there is no reply")
	})
	t.Run("gateway certificate from another CA", func(t *testing.T) {
		other := testpki.NewCA(t, "other")
		_, err := g.client(aix1, other.Pool()).Dial(ctx, echo)
		assert.ErrorContains(t, err, "certificate")
	})
	t.Run("dial failure", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		closed := netip.MustParseAddrPort(ln.Addr().String())
		ln.Close()
		rejected(t, g.client(aix1, g.serviceCA.Pool()), closed, "dial")
	})
}

func TestGatewayServerNameIsChecked(t *testing.T) {
	echo := echoServer(t)
	g := startGateway(t, nil)
	wrong := g.serviceCA.Server(t, "something-else.default.svc")
	g.srv.Certificate = func() (*tls.Certificate, error) { return &wrong.TLS, nil }
	aix1 := g.clientCA.Client(t, "system:node:aix1", "system:nodes")
	_, err := g.client(aix1, g.serviceCA.Pool()).Dial(context.Background(), echo)
	assert.ErrorContains(t, err, ServerName)
}

func TestGatewayPerNodeLimit(t *testing.T) {
	echo := echoServer(t)
	g := startGateway(t, func(s *Server) { s.MaxConnsPerNode = 2 })
	ctx := context.Background()
	aix1 := g.client(g.clientCA.Client(t, "system:node:aix1", "system:nodes"), g.serviceCA.Pool())
	aix2 := g.client(g.clientCA.Client(t, "system:node:aix2", "system:nodes"), g.serviceCA.Pool())
	var open []net.Conn
	for range 2 {
		c, err := aix1.Dial(ctx, echo)
		require.NoError(t, err)
		open = append(open, c)
	}
	_, err := aix1.Dial(ctx, echo)
	var rej *RejectedError
	require.ErrorAs(t, err, &rej)
	assert.Contains(t, rej.Reason, "too many")

	c, err := aix2.Dial(ctx, echo)
	require.NoError(t, err, "the limit is per node")
	c.Close()

	open[0].Close()
	require.Eventually(t, func() bool {
		c, err := aix1.Dial(ctx, echo)
		if err != nil {
			return false
		}
		c.Close()
		return true
	}, 5*time.Second, 20*time.Millisecond, "a closed connection frees its slot")
	open[1].Close()
}

func TestClientFailsOver(t *testing.T) {
	echo := echoServer(t)
	g := startGateway(t, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	dead := ln.Addr().String()
	ln.Close()

	c := g.client(g.clientCA.Client(t, "system:node:aix1", "system:nodes"), g.serviceCA.Pool(), dead, g.addr)
	for range 3 {
		conn, err := c.Dial(context.Background(), echo)
		require.NoError(t, err)
		assert.Equal(t, "x", roundTrip(t, conn, "x"))
		conn.Close()
	}
	assert.Equal(t, g.addr, c.order()[0], "the working endpoint is preferred")
	assert.Equal(t, dead, c.order()[1], "the failed one is tried last")

	_, err = (&Client{Endpoints: func() []string { return nil }}).Dial(context.Background(), echo)
	assert.ErrorIs(t, err, ErrNoGateway)
}

func TestGatewayRefusesBeforeClientCAIsLoaded(t *testing.T) {
	echo := echoServer(t)
	g := startGateway(t, func(s *Server) { s.ClientCAs = func() *x509.CertPool { return nil } })
	_, err := g.client(g.clientCA.Client(t, "system:node:aix1", "system:nodes"), g.serviceCA.Pool()).Dial(context.Background(), echo)
	assert.Error(t, err)
}

func tcpPair(t *testing.T) (net.Conn, net.Conn) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	ch := make(chan net.Conn)
	go func() { c, _ := ln.Accept(); ch <- c }()
	a, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	return a, <-ch
}

func TestSpliceIdleTimeout(t *testing.T) {
	client, a := tcpPair(t)
	b, server := tcpPair(t)
	defer client.Close()
	defer server.Close()
	done := make(chan error)
	go func() { _, _, err := Splice(a, b, 150*time.Millisecond); done <- err }()

	// Traffic in one direction keeps the whole connection alive.
	for range 6 {
		_, err := client.Write([]byte("k"))
		require.NoError(t, err)
		time.Sleep(50 * time.Millisecond)
	}
	buf := make([]byte, 16)
	_ = server.SetReadDeadline(time.Now().Add(time.Second))
	n, err := io.ReadAtLeast(server, buf, 6)
	require.NoError(t, err)
	assert.Equal(t, "kkkkkk", string(buf[:n]))
	select {
	case err := <-done:
		t.Fatalf("splice ended while active: %v", err)
	default:
	}
	// Silence ends it.
	select {
	case err := <-done:
		assert.ErrorIs(t, err, os.ErrDeadlineExceeded)
	case <-time.After(2 * time.Second):
		t.Fatal("idle connection was not closed")
	}
}

func TestKeyPairReloader(t *testing.T) {
	ca := testpki.NewCA(t, "ca")
	dir := t.TempDir()
	path := filepath.Join(dir, "kubelet-client-current.pem")
	first := ca.Client(t, "system:node:aix1", "system:nodes")
	require.NoError(t, os.WriteFile(path, first.Combined(), 0o600))
	k := &KeyPairReloader{CertFile: path, KeyFile: path}
	got, err := k.Get()
	require.NoError(t, err)
	assert.Equal(t, first.TLS.Certificate[0], got.Certificate[0])

	// Rotation: the kubelet points the symlink at a new file.
	second := ca.Client(t, "system:node:aix1", "system:nodes")
	next := filepath.Join(dir, "kubelet-client-2.pem")
	require.NoError(t, os.WriteFile(next, second.Combined(), 0o600))
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Symlink(next, path))
	got, err = k.Get()
	require.NoError(t, err)
	assert.Equal(t, second.TLS.Certificate[0], got.Certificate[0])

	// A broken file keeps the previous pair.
	require.NoError(t, os.WriteFile(next, []byte("garbage, and longer than before so the size differs"), 0o600))
	got, err = k.Get()
	require.NoError(t, err)
	assert.Equal(t, second.TLS.Certificate[0], got.Certificate[0])

	_, err = (&KeyPairReloader{CertFile: filepath.Join(dir, "missing"), KeyFile: filepath.Join(dir, "missing")}).Get()
	assert.Error(t, err)
}

func TestWatchConfigMapCA(t *testing.T) {
	ca1, ca2 := testpki.NewCA(t, "one"), testpki.NewCA(t, "two")
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ClientCANamespace, Name: ClientCAConfigMap},
		Data:       map[string]string{ClientCAKey: string(ca1.PEM)},
	}
	kube := fake.NewSimpleClientset(cm)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var b CABundle
	synced, err := WatchConfigMapCA(ctx, kube, ClientCANamespace, ClientCAConfigMap, ClientCAKey, &b)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return synced() && b.Pool() != nil }, 5*time.Second, 10*time.Millisecond)
	assert.True(t, b.Pool().Equal(ca1.Pool()))

	cm.Data[ClientCAKey] = string(ca1.PEM) + string(ca2.PEM)
	_, err = kube.CoreV1().ConfigMaps(ClientCANamespace).Update(ctx, cm, metav1.UpdateOptions{})
	require.NoError(t, err)
	both := ca1.Pool()
	both.AddCert(ca2.Cert)
	require.Eventually(t, func() bool { return b.Pool().Equal(both) }, 5*time.Second, 10*time.Millisecond, "reloaded on change")

	cm.Data[ClientCAKey] = "not a certificate"
	_, err = kube.CoreV1().ConfigMaps(ClientCANamespace).Update(ctx, cm, metav1.UpdateOptions{})
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond)
	assert.True(t, b.Pool().Equal(both), "an invalid bundle keeps the previous one")
}

func TestAIXNodes(t *testing.T) {
	node := func(name, os string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{OSLabel: os}}}
	}
	kube := fake.NewSimpleClientset(node("aix1", "aix"), node("worker-0", "linux"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := WatchAIXNodes(ctx, kube)
	require.Eventually(t, n.HasSynced, 5*time.Second, 10*time.Millisecond)
	assert.NoError(t, n.AuthorizeNode("aix1"))
	assert.Error(t, n.AuthorizeNode("worker-0"))
	assert.Error(t, n.AuthorizeNode("missing"))

	_, err := kube.CoreV1().Nodes().Create(ctx, node("aix2", "aix"), metav1.CreateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return n.AuthorizeNode("aix2") == nil }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, kube.CoreV1().Nodes().Delete(ctx, "aix1", metav1.DeleteOptions{}))
	require.Eventually(t, func() bool { return n.AuthorizeNode("aix1") != nil }, 5*time.Second, 10*time.Millisecond, "a deleted node loses access")
}

func TestServeReturnsWithOpenConnections(t *testing.T) {
	echo := echoServer(t)
	g := startGateway(t, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = g.srv.Serve(ctx, ln); close(done) }()
	c := g.client(g.clientCA.Client(t, "system:node:aix1", "system:nodes"), g.serviceCA.Pool(), ln.Addr().String())
	conn, err := c.Dial(context.Background(), echo)
	require.NoError(t, err)
	defer conn.Close()
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Serve waited for an open tunnel")
	}
}
