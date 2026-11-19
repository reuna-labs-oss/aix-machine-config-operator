package aix

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
)

// Loopback interface operations used by the service proxy to host ClusterIPs
// locally. (verify on AIX: command path and alias/delete syntax.)
const (
	CmdIfconfig = "/usr/sbin/ifconfig"
	// LoopbackInterface is the AIX loopback interface.
	LoopbackInterface = "lo0"
)

// ParseIfconfigInet returns the IPv4 addresses in `ifconfig <if>` output,
// i.e. every "inet <addr> netmask ..." line. On AIX:
//
//	lo0: flags=e08084b,c0<UP,BROADCAST,LOOPBACK,RUNNING,...>
//		inet 127.0.0.1 netmask 0xff000000 broadcast 127.255.255.255
//		inet 172.30.0.10 netmask 0xffffffff
//		inet6 ::1%1/128
func ParseIfconfigInet(out []byte) ([]netip.Addr, error) {
	var addrs []netip.Addr
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "inet" {
			continue
		}
		a, err := netip.ParseAddr(f[1])
		if err != nil {
			return nil, fmt.Errorf("unexpected ifconfig line %q: %w", strings.TrimSpace(line), err)
		}
		addrs = append(addrs, a)
	}
	return addrs, nil
}

// LoopbackAddrs returns the IPv4 addresses configured on lo0.
func LoopbackAddrs(ctx context.Context, r Runner) ([]netip.Addr, error) {
	out, err := r.Run(ctx, CmdIfconfig, LoopbackInterface)
	if err != nil {
		return nil, err
	}
	return ParseIfconfigInet(out)
}

// AddLoopbackAlias adds ip/32 to lo0:
// `ifconfig lo0 alias <ip> netmask 255.255.255.255`. The alias is not
// persistent across reboots (it is not written to the ODM).
func AddLoopbackAlias(ctx context.Context, r Runner, ip netip.Addr) error {
	if !ip.Is4() {
		return fmt.Errorf("loopback alias %s: only IPv4 is supported", ip)
	}
	_, err := r.Run(ctx, CmdIfconfig, LoopbackInterface, "alias", ip.String(), "netmask", "255.255.255.255")
	return err
}

// DeleteLoopbackAlias removes ip from lo0: `ifconfig lo0 delete <ip>`.
func DeleteLoopbackAlias(ctx context.Context, r Runner, ip netip.Addr) error {
	_, err := r.Run(ctx, CmdIfconfig, LoopbackInterface, "delete", ip.String())
	return err
}
