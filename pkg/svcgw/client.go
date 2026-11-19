package svcgw

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/netip"
	"sync"
	"time"
)

// ErrNoGateway is returned when no gateway endpoint is known.
var ErrNoGateway = errors.New("no aix-service-gateway endpoint is known")

// Client is the AIX side: it opens tunnels to ClusterIP destinations through
// one of the gateway's endpoints (Linux node IP and the Service's nodePort),
// failing over between them.
type Client struct {
	// Endpoints returns the candidate gateway addresses, host:port.
	Endpoints func() []string
	// RootCAs returns the pool the gateway's serving certificate is
	// verified against (the OpenShift service CA), or nil if not loaded.
	RootCAs func() *x509.CertPool
	// Certificate returns the client certificate (the node's kubelet
	// client certificate).
	Certificate func() (*tls.Certificate, error)
	// DialTimeout bounds the TCP connect and TLS handshake to one endpoint.
	DialTimeout time.Duration
	// ReplyTimeout bounds the wait for the gateway's reply; the gateway's
	// own dial to the destination happens within it.
	ReplyTimeout time.Duration
	// FailedBackoff is how long a failed endpoint is tried last.
	FailedBackoff time.Duration

	mu        sync.Mutex
	preferred string
	failed    map[string]time.Time
}

// Dial opens a tunnel to dest. A *RejectedError means the gateway refused the
// destination (it is not retried through other endpoints); any other error
// means no endpoint could be reached.
func (c *Client) Dial(ctx context.Context, dest netip.AddrPort) (net.Conn, error) {
	order := c.order()
	if len(order) == 0 {
		return nil, ErrNoGateway
	}
	var errs []error
	for _, ep := range order {
		conn, err := c.dialOne(ctx, ep, dest)
		if err == nil {
			c.mu.Lock()
			c.preferred = ep
			delete(c.failed, ep)
			c.mu.Unlock()
			return conn, nil
		}
		var rej *RejectedError
		if errors.As(err, &rej) {
			return nil, err
		}
		errs = append(errs, fmt.Errorf("%s: %w", ep, err))
		c.mu.Lock()
		if c.failed == nil {
			c.failed = map[string]time.Time{}
		}
		c.failed[ep] = time.Now()
		if c.preferred == ep {
			c.preferred = ""
		}
		c.mu.Unlock()
		if ctx.Err() != nil {
			break
		}
	}
	return nil, fmt.Errorf("no aix-service-gateway endpoint reachable: %w", errors.Join(errs...))
}

// order returns the endpoints to try: the last one that worked, then the
// healthy ones in random order (spreading AIX nodes across gateway nodes),
// then the ones that failed recently.
func (c *Client) order() []string {
	eps := c.Endpoints()
	c.mu.Lock()
	defer c.mu.Unlock()
	backoff := orDefault(c.FailedBackoff, 30*time.Second)
	var first, healthy, failed []string
	for _, ep := range eps {
		switch t, ok := c.failed[ep]; {
		case ep == c.preferred:
			first = append(first, ep)
		case ok && time.Since(t) < backoff:
			failed = append(failed, ep)
		default:
			healthy = append(healthy, ep)
		}
	}
	rand.Shuffle(len(healthy), func(i, j int) { healthy[i], healthy[j] = healthy[j], healthy[i] })
	return append(append(first, healthy...), failed...)
}

func (c *Client) dialOne(ctx context.Context, ep string, dest netip.AddrPort) (net.Conn, error) {
	roots := c.RootCAs()
	if roots == nil {
		return nil, errors.New("service CA bundle is not loaded yet")
	}
	dialTimeout := orDefault(c.DialTimeout, 5*time.Second)
	d := net.Dialer{Timeout: dialTimeout}
	raw, err := d.DialContext(ctx, "tcp", ep)
	if err != nil {
		return nil, err
	}
	conn := tls.Client(raw, &tls.Config{
		MinVersion: tls.VersionTLS13,
		ServerName: ServerName,
		RootCAs:    roots,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return c.Certificate()
		},
	})
	_ = conn.SetDeadline(time.Now().Add(dialTimeout + orDefault(c.ReplyTimeout, 15*time.Second)))
	hctx, cancel := context.WithTimeout(ctx, dialTimeout)
	err = conn.HandshakeContext(hctx)
	cancel()
	if err == nil {
		_, err = io.WriteString(conn, FormatRequest(dest))
	}
	if err == nil {
		err = ReadReply(conn)
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}
