package svcgw

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"k8s.io/klog/v2"
)

// NodeAuthorizer decides whether a node, already authenticated by its client
// certificate, may use the gateway.
type NodeAuthorizer interface {
	AuthorizeNode(name string) error
}

// Server is the gateway side: it accepts TLS connections from AIX nodes and
// forwards each to one ClusterIP destination.
type Server struct {
	// Certificate returns the serving certificate.
	Certificate func() (*tls.Certificate, error)
	// ClientCAs returns the pool client certificates are verified against
	// (the kube-apiserver client CA), or nil while it is not loaded.
	ClientCAs func() *x509.CertPool
	// Nodes authorizes the node named by a verified client certificate.
	Nodes NodeAuthorizer
	// Destinations returns the networks connections may be forwarded to.
	Destinations func() Allowlist
	// MaxConnsPerNode bounds the concurrent connections of one node
	// (0: unlimited).
	MaxConnsPerNode int
	// HandshakeTimeout bounds the TLS handshake plus the request line.
	HandshakeTimeout time.Duration
	// DialTimeout bounds the connection to the destination.
	DialTimeout time.Duration
	// IdleTimeout aborts a connection with no traffic in either direction.
	IdleTimeout time.Duration
	// Dial connects to the destination; nil uses net.Dialer.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)

	mu     sync.Mutex
	active map[string]int
}

// TLSConfig returns the server TLS configuration. The client CA pool and the
// serving certificate are looked up for every handshake, so both can rotate
// without a restart.
func (s *Server) TLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			pool := s.ClientCAs()
			if pool == nil {
				return nil, errors.New("client CA bundle is not loaded yet")
			}
			return &tls.Config{
				MinVersion: tls.VersionTLS13,
				ClientAuth: tls.RequireAndVerifyClientCert,
				ClientCAs:  pool,
				GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
					return s.Certificate()
				},
			}, nil
		},
	}
}

// Serve accepts connections on ln until ctx is done.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	tln := tls.NewListener(ln, s.TLSConfig())
	stop := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		c, err := tln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			klog.Warningf("aix-service-gateway: accept: %v", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.handle(ctx, c.(*tls.Conn))
		}()
	}
}

func (s *Server) acquire(node string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil {
		s.active = map[string]int{}
	}
	if s.MaxConnsPerNode > 0 && s.active[node] >= s.MaxConnsPerNode {
		return false
	}
	s.active[node]++
	return true
}

func (s *Server) release(node string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active[node]--; s.active[node] <= 0 {
		delete(s.active, node)
	}
}

func (s *Server) handle(ctx context.Context, conn *tls.Conn) {
	start := time.Now()
	defer conn.Close()
	// On shutdown, cut the connection so Serve does not wait for it to idle out.
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
	from := conn.RemoteAddr().String()
	hsTimeout := orDefault(s.HandshakeTimeout, 10*time.Second)
	_ = conn.SetDeadline(start.Add(hsTimeout))

	hctx, cancel := context.WithTimeout(ctx, hsTimeout)
	err := conn.HandshakeContext(hctx)
	cancel()
	if err != nil {
		klog.V(2).Infof("aix-service-gateway: handshake from %s failed: %v", from, err)
		return
	}
	// RequireAndVerifyClientCert guarantees a verified leaf.
	node, err := NodeNameFromCert(conn.ConnectionState().PeerCertificates[0])
	if err == nil {
		err = s.Nodes.AuthorizeNode(node)
	}
	if err != nil {
		klog.Warningf("aix-service-gateway: refused %s: %v", from, err)
		_ = WriteReply(conn, fmt.Errorf("unauthorized: %w", err))
		return
	}
	if !s.acquire(node) {
		klog.Warningf("aix-service-gateway: node %s has %d connections open; refusing another", node, s.MaxConnsPerNode)
		_ = WriteReply(conn, errors.New("too many connections from this node"))
		return
	}
	defer s.release(node)

	dest, err := ReadRequest(conn)
	if err != nil {
		klog.V(2).Infof("aix-service-gateway: node %s: bad request: %v", node, err)
		_ = WriteReply(conn, err)
		return
	}
	if err := s.Destinations().Check(dest); err != nil {
		klog.Warningf("aix-service-gateway: node %s: %v", node, err)
		_ = WriteReply(conn, err)
		return
	}
	dial := s.Dial
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	dctx, cancel := context.WithTimeout(ctx, orDefault(s.DialTimeout, 10*time.Second))
	backend, err := dial(dctx, "tcp", dest.String())
	cancel()
	if err != nil {
		klog.V(2).Infof("aix-service-gateway: node=%s dest=%s dial failed: %v", node, dest, err)
		_ = WriteReply(conn, fmt.Errorf("dial %s: %w", dest, err))
		return
	}
	defer backend.Close()
	if err := WriteReply(conn, nil); err != nil {
		return
	}
	_ = conn.SetDeadline(time.Time{})
	sent, received, err := Splice(conn, backend, s.IdleTimeout)
	klog.V(2).Infof("aix-service-gateway: node=%s dest=%s from=%s sent=%d received=%d duration=%s err=%v",
		node, dest, from, sent, received, time.Since(start).Round(time.Millisecond), err)
}

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}
