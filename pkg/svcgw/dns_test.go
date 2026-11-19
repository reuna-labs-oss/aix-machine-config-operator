package svcgw

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dnsQuery builds a query for name/A, with an EDNS0 OPT record advertising
// udpSize if it is non-zero.
func dnsQuery(id uint16, name string, udpSize uint16) []byte {
	m := make([]byte, 12)
	binary.BigEndian.PutUint16(m[0:], id)
	m[2] = 0x01 // RD
	binary.BigEndian.PutUint16(m[4:], 1)
	for _, l := range bytes.Split([]byte(name), []byte(".")) {
		m = append(m, byte(len(l)))
		m = append(m, l...)
	}
	m = append(m, 0, 0, 1, 0, 1) // root, A, IN
	if udpSize != 0 {
		binary.BigEndian.PutUint16(m[10:], 1)
		m = append(m, 0)                              // root name
		m = binary.BigEndian.AppendUint16(m, 41)      // OPT
		m = binary.BigEndian.AppendUint16(m, udpSize) // class = payload size
		m = append(m, 0, 0, 0, 0, 0, 0)               // TTL, RDLEN
	}
	return m
}

// dnsAnswer answers q with n bytes of (opaque) answer data.
func dnsAnswer(q []byte, n int) []byte {
	r := append([]byte(nil), q...)
	r[2] |= 0x80 // QR
	binary.BigEndian.PutUint16(r[6:], 1)
	return append(r, make([]byte, n)...)
}

func TestTCPFraming(t *testing.T) {
	var b bytes.Buffer
	q := dnsQuery(7, "kubernetes.default.svc.cluster.local", 0)
	require.NoError(t, WriteTCPMessage(&b, q))
	assert.Equal(t, uint16(len(q)), binary.BigEndian.Uint16(b.Bytes()))
	got, err := ReadTCPMessage(&b)
	require.NoError(t, err)
	assert.Equal(t, q, got)
	assert.Error(t, WriteTCPMessage(&b, make([]byte, 70000)))
	_, err = ReadTCPMessage(bytes.NewReader([]byte{0, 5, 1, 2}))
	assert.Error(t, err, "short message")
}

func TestUDPPayloadLimit(t *testing.T) {
	assert.Equal(t, 512, UDPPayloadLimit(dnsQuery(1, "a.b", 0)))
	assert.Equal(t, 1232, UDPPayloadLimit(dnsQuery(1, "a.b", 1232)))
	assert.Equal(t, 512, UDPPayloadLimit(dnsQuery(1, "a.b", 100)), "below 512 means 512")
	assert.Equal(t, 512, UDPPayloadLimit([]byte{1, 2, 3}))
	bad := dnsQuery(1, "a.b", 4096)
	assert.Equal(t, 512, UDPPayloadLimit(bad[:len(bad)-3]), "truncated OPT")
}

func TestTruncateResponse(t *testing.T) {
	q := dnsQuery(0xbeef, "big.example.com", 0)
	small := dnsAnswer(q, 100)
	assert.Equal(t, small, TruncateResponse(q, small, 512))

	big := dnsAnswer(q, 2000)
	tr := TruncateResponse(q, big, 512)
	assert.Equal(t, len(q), len(tr), "header and question only")
	assert.Equal(t, []byte{0xbe, 0xef}, tr[:2])
	assert.NotZero(t, tr[2]&0x02, "TC set")
	assert.NotZero(t, tr[2]&0x80, "still a response")
	assert.Equal(t, uint16(1), binary.BigEndian.Uint16(tr[4:]))
	assert.Equal(t, []byte{0, 0, 0, 0, 0, 0}, tr[6:12])
	assert.Equal(t, q[12:], tr[12:])

	// The EDNS size from the query is honoured.
	q = dnsQuery(1, "big.example.com", 4096)
	big = dnsAnswer(q, 2000)
	assert.Equal(t, big, TruncateResponse(q, big, UDPPayloadLimit(q)))
}

// dnsServer answers length-prefixed queries; it closes each connection after
// closeAfter answers (0: never).
func dnsServer(t *testing.T, closeAfter int, conns *atomic.Int32) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			go func() {
				defer c.Close()
				for i := 0; closeAfter == 0 || i < closeAfter; i++ {
					q, err := ReadTCPMessage(c)
					if err != nil {
						return
					}
					if WriteTCPMessage(c, dnsAnswer(q, 16)) != nil {
						return
					}
				}
			}()
		}
	}()
	return ln.Addr().String()
}

func TestTunnelPoolReusesAndRecovers(t *testing.T) {
	var conns atomic.Int32
	addr := dnsServer(t, 2, &conns)
	pool := &TunnelPool{Dial: func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}}
	defer pool.Close()
	ctx := context.Background()
	for i := range 5 {
		q := dnsQuery(uint16(i), "x.y", 0)
		resp, err := pool.Exchange(ctx, q)
		require.NoError(t, err, "query %d", i)
		assert.Equal(t, q[:2], resp[:2])
		// Let the server's close after every second answer land, so the
		// next exchange finds a dead pooled tunnel and must retry.
		time.Sleep(10 * time.Millisecond)
	}
	assert.Equal(t, int32(3), conns.Load(), "two answers per tunnel")
}

func TestTunnelPoolDialError(t *testing.T) {
	pool := &TunnelPool{Dial: func(context.Context) (net.Conn, error) { return nil, errors.New("no gateway") }}
	_, err := pool.Exchange(context.Background(), dnsQuery(1, "x", 0))
	assert.EqualError(t, err, "no gateway")
}

func TestServeDNSUDP(t *testing.T) {
	var conns atomic.Int32
	addr := dnsServer(t, 0, &conns)
	pool := &TunnelPool{Dial: func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}}
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- ServeDNSUDP(ctx, pc, pool, time.Second, 4) }()

	c, err := net.Dial("udp", pc.LocalAddr().String())
	require.NoError(t, err)
	defer c.Close()
	for i := range 3 {
		q := dnsQuery(uint16(100+i), "dns-default.openshift-dns.svc", 0)
		_, err = c.Write(q)
		require.NoError(t, err)
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 1500)
		n, err := c.Read(buf)
		require.NoError(t, err)
		assert.Equal(t, dnsAnswer(q, 16), buf[:n])
	}
	assert.Equal(t, int32(1), conns.Load(), "one pooled tunnel serves sequential queries")
	cancel()
	require.NoError(t, <-done)
}
