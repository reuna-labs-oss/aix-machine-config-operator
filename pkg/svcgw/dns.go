package svcgw

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"k8s.io/klog/v2"
)

// DNS over the gateway. The gateway carries TCP only, so the AIX proxy
// answers UDP queries for the cluster DNS Service by relaying each one as
// DNS over TCP (RFC 1035 §4.2.2: a two-byte length prefix) through a pooled
// tunnel, and returns the answer in a UDP datagram, truncated (TC bit) if it
// does not fit what the client accepts, so the client retries over TCP.

const (
	dnsHeaderLen     = 12
	dnsMinUDPPayload = 512
	dnsTypeOPT       = 41
)

var errShortDNS = errors.New("malformed DNS message")

// WriteTCPMessage writes msg with its two-byte length prefix.
func WriteTCPMessage(w io.Writer, msg []byte) error {
	if len(msg) > 0xffff {
		return fmt.Errorf("DNS message of %d bytes is too long", len(msg))
	}
	buf := make([]byte, 2+len(msg))
	binary.BigEndian.PutUint16(buf, uint16(len(msg)))
	copy(buf[2:], msg)
	_, err := w.Write(buf)
	return err
}

// ReadTCPMessage reads one length-prefixed DNS message.
func ReadTCPMessage(r io.Reader) ([]byte, error) {
	var l [2]byte
	if _, err := io.ReadFull(r, l[:]); err != nil {
		return nil, err
	}
	msg := make([]byte, binary.BigEndian.Uint16(l[:]))
	if _, err := io.ReadFull(r, msg); err != nil {
		return nil, err
	}
	return msg, nil
}

// skipName returns the offset after the domain name starting at off.
func skipName(msg []byte, off int) (int, error) {
	for {
		if off >= len(msg) {
			return 0, errShortDNS
		}
		l := int(msg[off])
		switch {
		case l == 0:
			return off + 1, nil
		case l&0xc0 == 0xc0: // compression pointer ends the name
			if off+2 > len(msg) {
				return 0, errShortDNS
			}
			return off + 2, nil
		case l&0xc0 != 0:
			return 0, errShortDNS
		default:
			off += 1 + l
		}
	}
}

// questionEnd returns the offset after the question section.
func questionEnd(msg []byte) (int, error) {
	if len(msg) < dnsHeaderLen {
		return 0, errShortDNS
	}
	off := dnsHeaderLen
	for range binary.BigEndian.Uint16(msg[4:]) {
		var err error
		if off, err = skipName(msg, off); err != nil {
			return 0, err
		}
		if off += 4; off > len(msg) {
			return 0, errShortDNS
		}
	}
	return off, nil
}

// UDPPayloadLimit returns the largest UDP response the query's sender
// accepts: its EDNS0 OPT payload size, or 512 bytes without EDNS0.
func UDPPayloadLimit(query []byte) int {
	off, err := questionEnd(query)
	if err != nil {
		return dnsMinUDPPayload
	}
	an := int(binary.BigEndian.Uint16(query[6:]))
	ns := int(binary.BigEndian.Uint16(query[8:]))
	ar := int(binary.BigEndian.Uint16(query[10:]))
	for i := range an + ns + ar {
		if off, err = skipName(query, off); err != nil || off+10 > len(query) {
			return dnsMinUDPPayload
		}
		typ := binary.BigEndian.Uint16(query[off:])
		class := int(binary.BigEndian.Uint16(query[off+2:]))
		rdlen := int(binary.BigEndian.Uint16(query[off+8:]))
		if i >= an+ns && typ == dnsTypeOPT {
			return max(class, dnsMinUDPPayload)
		}
		off += 10 + rdlen
	}
	return dnsMinUDPPayload
}

// TruncateResponse returns resp unchanged if it fits in limit bytes.
// Otherwise it returns resp's header with the TC bit set and only the
// question section (taken from the query), which tells the client to retry
// over TCP.
func TruncateResponse(query, resp []byte, limit int) []byte {
	if len(resp) <= limit || len(resp) < dnsHeaderLen {
		return resp
	}
	out := make([]byte, dnsHeaderLen, limit)
	copy(out, resp[:dnsHeaderLen])
	out[2] |= 0x02 // TC
	clear(out[4:dnsHeaderLen])
	if qEnd, err := questionEnd(query); err == nil && qEnd <= limit {
		copy(out[4:6], query[4:6])
		out = append(out, query[dnsHeaderLen:qEnd]...)
	}
	return out
}

// TunnelPool reuses tunnels to a DNS server for DNS-over-TCP exchanges, one
// exchange at a time per tunnel.
type TunnelPool struct {
	// Dial opens a new tunnel to the DNS server.
	Dial func(ctx context.Context) (net.Conn, error)
	// MaxIdle is the number of idle tunnels kept (default 4).
	MaxIdle int
	// IdleTimeout drops tunnels idle for longer (default 30s), before the
	// DNS server or the gateway would close them.
	IdleTimeout time.Duration

	mu     sync.Mutex
	idle   []pooledConn
	closed bool
}

type pooledConn struct {
	net.Conn
	lastUsed time.Time
}

func (p *TunnelPool) get(ctx context.Context) (net.Conn, bool, error) {
	p.mu.Lock()
	idleTimeout := orDefault(p.IdleTimeout, 30*time.Second)
	for len(p.idle) > 0 {
		c := p.idle[len(p.idle)-1]
		p.idle = p.idle[:len(p.idle)-1]
		if time.Since(c.lastUsed) < idleTimeout {
			p.mu.Unlock()
			return c.Conn, true, nil
		}
		_ = c.Close()
	}
	p.mu.Unlock()
	c, err := p.Dial(ctx)
	return c, false, err
}

func (p *TunnelPool) put(c net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	maxIdle := p.MaxIdle
	if maxIdle <= 0 {
		maxIdle = 4
	}
	if p.closed || len(p.idle) >= maxIdle {
		_ = c.Close()
		return
	}
	p.idle = append(p.idle, pooledConn{c, time.Now()})
}

// Close closes the idle tunnels; tunnels in use are closed when returned.
func (p *TunnelPool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for _, c := range p.idle {
		_ = c.Close()
	}
	p.idle = nil
}

// Exchange sends query and returns the response. A failure on a reused
// tunnel (which the server may have closed while it sat idle) is retried
// once on a new one.
func (p *TunnelPool) Exchange(ctx context.Context, query []byte) ([]byte, error) {
	if len(query) < dnsHeaderLen {
		return nil, errShortDNS
	}
	for {
		c, reused, err := p.get(ctx)
		if err != nil {
			return nil, err
		}
		resp, err := exchange(ctx, c, query)
		if err == nil {
			p.put(c)
			return resp, nil
		}
		_ = c.Close()
		if !reused || ctx.Err() != nil {
			return nil, err
		}
	}
}

func exchange(ctx context.Context, c net.Conn, query []byte) ([]byte, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(5 * time.Second)
	}
	_ = c.SetDeadline(deadline)
	if err := WriteTCPMessage(c, query); err != nil {
		return nil, err
	}
	resp, err := ReadTCPMessage(c)
	if err != nil {
		return nil, err
	}
	if len(resp) < dnsHeaderLen || resp[0] != query[0] || resp[1] != query[1] {
		return nil, errors.New("DNS response does not match the query")
	}
	return resp, nil
}

// ServeDNSUDP answers DNS queries arriving on pc through pool until pc is
// closed or ctx is done. At most maxInflight queries are relayed at once;
// further queries are dropped, as is any query whose relay fails, and the
// client retries.
func ServeDNSUDP(ctx context.Context, pc net.PacketConn, pool *TunnelPool, timeout time.Duration, maxInflight int) error {
	stop := context.AfterFunc(ctx, func() { _ = pc.Close() })
	defer stop()
	if maxInflight <= 0 {
		maxInflight = 128
	}
	sem := make(chan struct{}, maxInflight)
	var wg sync.WaitGroup
	defer wg.Wait()
	buf := make([]byte, 0xffff)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			klog.Warningf("dns: reading from %s: %v", pc.LocalAddr(), err)
			continue
		}
		if n < dnsHeaderLen {
			continue
		}
		select {
		case sem <- struct{}{}:
		default:
			klog.V(2).Infof("dns: %d queries in flight; dropping one from %s", maxInflight, from)
			continue
		}
		query := append([]byte(nil), buf[:n]...)
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			qctx, cancel := context.WithTimeout(ctx, orDefault(timeout, 5*time.Second))
			defer cancel()
			resp, err := pool.Exchange(qctx, query)
			if err != nil {
				klog.V(2).Infof("dns: relaying query from %s: %v", from, err)
				return
			}
			if _, err := pc.WriteTo(TruncateResponse(query, resp, UDPPayloadLimit(query)), from); err != nil {
				klog.V(2).Infof("dns: answering %s: %v", from, err)
			}
		}()
	}
}
