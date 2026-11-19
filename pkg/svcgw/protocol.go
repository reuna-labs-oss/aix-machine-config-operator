// Package svcgw implements the AIX service gateway: a TLS tunnel that lets
// AIX nodes, which have no kube-proxy, reach the cluster's ClusterIP
// Services through a gateway Deployment running on Linux nodes.
//
// The wire protocol, after a mutually authenticated TLS 1.3 handshake, is:
//
//	client → gateway   "tcp <ip>:<port>\n"
//	gateway → client   "ok\n"  or  "err <reason>\n"
//
// followed, after "ok", by the raw byte stream in both directions. Either side
// half-closes with a TLS close_notify when its input ends. See
// docs/service-gateway.md.
//
// This package depends only on the standard library and client-go, so the
// AIX agent can import it.
package svcgw

import (
	"errors"
	"fmt"
	"io"
	"net/netip"
	"strings"
)

const (
	// ServiceName is the name of the gateway Service.
	ServiceName = "aix-service-gateway"
	// DefaultNamespace is the AMCO namespace the gateway runs in.
	DefaultNamespace = "aix-machine-config-operator"
	// ServerName is the name the client verifies the gateway's serving
	// certificate against. The OpenShift service CA issues the certificate
	// for the Service's DNS name; AIX nodes connect to a node IP instead, so
	// they set this name explicitly.
	ServerName = ServiceName + "." + DefaultNamespace + ".svc"
	// MaxLineLength bounds a request or reply line, including the newline.
	MaxLineLength = 256
)

// ErrBadRequest is wrapped by ParseRequest errors.
var ErrBadRequest = errors.New("bad request")

// RejectedError is returned by ReadReply when the gateway answered "err".
// It is authoritative: retrying through another gateway replica gives the
// same answer.
type RejectedError struct{ Reason string }

func (e *RejectedError) Error() string { return "gateway refused: " + e.Reason }

// readLine reads up to and excluding '\n', one byte at a time so that no
// byte after the newline is consumed (the stream that follows belongs to the
// spliced connection).
func readLine(r io.Reader) (string, error) {
	var buf [MaxLineLength]byte
	n := 0
	for {
		if n == len(buf) {
			return "", fmt.Errorf("%w: line longer than %d bytes", ErrBadRequest, MaxLineLength)
		}
		if _, err := io.ReadFull(r, buf[n:n+1]); err != nil {
			if errors.Is(err, io.EOF) && n > 0 {
				err = io.ErrUnexpectedEOF
			}
			return "", err
		}
		if buf[n] == '\n' {
			return string(buf[:n]), nil
		}
		n++
	}
}

// FormatRequest returns the request line for dest.
func FormatRequest(dest netip.AddrPort) string {
	return "tcp " + dest.String() + "\n"
}

// ParseRequest parses a request line without its newline. Only "tcp" is
// supported, and the address must be a literal IP and port.
func ParseRequest(line string) (netip.AddrPort, error) {
	proto, addr, ok := strings.Cut(line, " ")
	if !ok {
		return netip.AddrPort{}, fmt.Errorf("%w: expected \"tcp <ip>:<port>\"", ErrBadRequest)
	}
	if proto != "tcp" {
		return netip.AddrPort{}, fmt.Errorf("%w: unsupported protocol %q", ErrBadRequest, proto)
	}
	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("%w: %v", ErrBadRequest, err)
	}
	if ap.Addr().Zone() != "" || ap.Port() == 0 {
		return netip.AddrPort{}, fmt.Errorf("%w: invalid destination %q", ErrBadRequest, addr)
	}
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), nil
}

// ReadRequest reads and parses one request line.
func ReadRequest(r io.Reader) (netip.AddrPort, error) {
	line, err := readLine(r)
	if err != nil {
		return netip.AddrPort{}, err
	}
	return ParseRequest(line)
}

// WriteReply writes "ok\n" for a nil err, otherwise "err <reason>\n".
func WriteReply(w io.Writer, err error) error {
	line := "ok\n"
	if err != nil {
		line = "err " + sanitizeReason(err.Error()) + "\n"
	}
	_, werr := io.WriteString(w, line)
	return werr
}

func sanitizeReason(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	if max := MaxLineLength - len("err \n"); len(s) > max {
		s = s[:max]
	}
	if s == "" {
		s = "unspecified"
	}
	return s
}

// ReadReply reads the gateway's reply. It returns nil for "ok" and a
// *RejectedError for "err <reason>".
func ReadReply(r io.Reader) error {
	line, err := readLine(r)
	if err != nil {
		return fmt.Errorf("reading gateway reply: %w", err)
	}
	if line == "ok" {
		return nil
	}
	if reason, ok := strings.CutPrefix(line, "err "); ok {
		return &RejectedError{Reason: reason}
	}
	return fmt.Errorf("malformed gateway reply %q", line)
}
