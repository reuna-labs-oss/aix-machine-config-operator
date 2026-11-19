package svcgw

import (
	"bytes"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseRequest(t *testing.T) {
	good := map[string]string{
		"tcp 172.30.0.10:53":       "172.30.0.10:53",
		"tcp [fd02::a]:443":        "[fd02::a]:443",
		"tcp [::ffff:10.0.0.1]:80": "10.0.0.1:80", // unmapped
	}
	for in, want := range good {
		got, err := ParseRequest(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got.String(), in)
	}
	for _, in := range []string{
		"", "tcp", "tcp ", "udp 172.30.0.10:53", "TCP 1.2.3.4:5", "tcp 172.30.0.10",
		"tcp 172.30.0.10:0", "tcp 172.30.0.10:65536", "tcp dns-default:53", "tcp  1.2.3.4:5",
		"tcp 1.2.3.4:5 extra", "tcp [fe80::1%eth0]:80", "tcp 1.2.3.4:5\r",
	} {
		_, err := ParseRequest(in)
		assert.ErrorIs(t, err, ErrBadRequest, "%q", in)
	}
}

func TestReadRequestStopsAtNewline(t *testing.T) {
	r := strings.NewReader("tcp 172.30.0.1:443\nPAYLOAD")
	dest, err := ReadRequest(r)
	require.NoError(t, err)
	assert.Equal(t, netip.MustParseAddrPort("172.30.0.1:443"), dest)
	rest, _ := io.ReadAll(r)
	assert.Equal(t, "PAYLOAD", string(rest), "bytes after the request belong to the stream")

	_, err = ReadRequest(strings.NewReader("tcp " + strings.Repeat("1", MaxLineLength) + "\n"))
	assert.ErrorIs(t, err, ErrBadRequest)
	_, err = ReadRequest(strings.NewReader("tcp 1.2.3.4:5"))
	assert.ErrorIs(t, err, io.ErrUnexpectedEOF)
	_, err = ReadRequest(strings.NewReader(""))
	assert.ErrorIs(t, err, io.EOF)
}

func TestReplies(t *testing.T) {
	var b bytes.Buffer
	require.NoError(t, WriteReply(&b, nil))
	require.NoError(t, WriteReply(&b, errors.New("dial 172.30.0.1:1: refused\nsecond line")))
	require.NoError(t, WriteReply(&b, errors.New(strings.Repeat("x", 1000))))
	assert.NoError(t, ReadReply(&b))
	var rej *RejectedError
	require.ErrorAs(t, ReadReply(&b), &rej)
	assert.Equal(t, "dial 172.30.0.1:1: refused second line", rej.Reason)
	require.ErrorAs(t, ReadReply(&b), &rej, "a long reason is cut to fit a line")
	assert.Error(t, ReadReply(strings.NewReader("yes\n")))
	assert.Error(t, ReadReply(strings.NewReader("")))
}

func TestFormatRequestRoundTrip(t *testing.T) {
	for _, s := range []string{"172.30.0.10:53", "[fd02::1]:8443"} {
		ap := netip.MustParseAddrPort(s)
		got, err := ReadRequest(strings.NewReader(FormatRequest(ap)))
		require.NoError(t, err)
		assert.Equal(t, ap, got)
	}
}

func TestAllowlist(t *testing.T) {
	a, err := ParseAllowlist([]string{"172.30.0.0/16", " fd02::/112", ""})
	require.NoError(t, err)
	assert.Equal(t, "172.30.0.0/16,fd02::/112", a.String())
	for _, ok := range []string{"172.30.0.10:53", "172.30.255.255:1", "[fd02::ffff]:443", "[::ffff:172.30.0.1]:443"} {
		assert.NoError(t, a.Check(netip.MustParseAddrPort(ok)), ok)
	}
	for _, bad := range []string{"172.31.0.1:53", "10.128.0.5:8080", "127.0.0.1:22", "[fd02::1:0]:443", "172.30.0.10:0"} {
		assert.ErrorIs(t, a.Check(netip.MustParseAddrPort(bad)), ErrForbidden, bad)
	}
	assert.ErrorIs(t, Allowlist(nil).Check(netip.MustParseAddrPort("172.30.0.10:53")), ErrForbidden, "empty list allows nothing")
	_, err = ParseAllowlist([]string{"172.30.0.0"})
	assert.Error(t, err)
	// Host bits are masked off.
	a, err = ParseAllowlist([]string{"172.30.4.7/16"})
	require.NoError(t, err)
	assert.Equal(t, "172.30.0.0/16", a.String())
}

func TestNodeNameFromCert(t *testing.T) {
	cert := func(cn string, orgs ...string) *x509.Certificate {
		return &x509.Certificate{Subject: pkix.Name{CommonName: cn, Organization: orgs}}
	}
	name, err := NodeNameFromCert(cert("system:node:aix-01.example.com", "system:nodes"))
	require.NoError(t, err)
	assert.Equal(t, "aix-01.example.com", name)
	name, err = NodeNameFromCert(cert("system:node:aix1", "other", "system:nodes"))
	require.NoError(t, err)
	assert.Equal(t, "aix1", name)

	for _, c := range []*x509.Certificate{
		cert("system:node:aix1"),                          // no group
		cert("system:node:aix1", "system:masters"),        // wrong group
		cert("system:node:", "system:nodes"),              // empty name
		cert("system:admin", "system:nodes"),              // not a node user
		cert("system:serviceaccount:x:y", "system:nodes"), // not a node user
		cert("System:Node:aix1", "system:nodes"),          // case matters
		cert("system:node:AIX1", "system:nodes"),          // node names are lower case
		cert("system:node:aix1/../x", "system:nodes"),     // not a DNS name
		cert("system:node:"+strings.Repeat("a", 254), "system:nodes"),
	} {
		_, err := NodeNameFromCert(c)
		assert.ErrorIs(t, err, ErrNotANode, "%s %v", c.Subject.CommonName, c.Subject.Organization)
	}
}
