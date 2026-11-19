package svcgw

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
)

// ErrForbidden is wrapped by Allowlist.Check errors.
var ErrForbidden = errors.New("destination not allowed")

// Allowlist is the set of networks the gateway forwards to: the cluster's
// Service network, so that AIX nodes reach ClusterIPs and nothing else.
type Allowlist []netip.Prefix

// ParseAllowlist parses CIDRs such as config.openshift.io Network
// .spec.serviceNetwork.
func ParseAllowlist(cidrs []string) (Allowlist, error) {
	var a Allowlist
	for _, c := range cidrs {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		p, err := netip.ParsePrefix(c)
		if err != nil {
			return nil, fmt.Errorf("service network %q: %w", c, err)
		}
		a = append(a, p.Masked())
	}
	return a, nil
}

// Check returns nil if dest lies inside one of the networks.
func (a Allowlist) Check(dest netip.AddrPort) error {
	addr := dest.Addr().Unmap()
	if !addr.IsValid() || dest.Port() == 0 {
		return fmt.Errorf("%w: %s", ErrForbidden, dest)
	}
	for _, p := range a {
		if p.Contains(addr) {
			return nil
		}
	}
	return fmt.Errorf("%w: %s is outside the service network", ErrForbidden, addr)
}

func (a Allowlist) String() string {
	s := make([]string, len(a))
	for i, p := range a {
		s[i] = p.String()
	}
	return strings.Join(s, ",")
}
