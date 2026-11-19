package svcproxy

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

// Host-level name resolution for selected Services.
//
// On RHCOS, the Linux-only node-resolver DaemonSet writes the internal image
// registry's ClusterIP into /etc/hosts, so that the node's container runtime
// can pull from image-registry.openshift-image-registry.svc:5000. Pulls on an
// AIX node are made by containerd in the global environment, which resolves
// names through the host resolver rather than cluster DNS. The proxy keeps an
// equivalent block in /etc/hosts; together with the ClusterIP listener the
// proxy already runs, that makes the internal registry pullable from AIX.

const (
	hostsBegin = "# BEGIN aix-service-proxy (managed; do not edit)"
	hostsEnd   = "# END aix-service-proxy"
)

// DefaultHostsServices are the Services published in /etc/hosts by default,
// the same one node-resolver publishes on RHCOS.
var DefaultHostsServices = []types.NamespacedName{{Namespace: "openshift-image-registry", Name: "image-registry"}}

// HostsLines returns the managed /etc/hosts lines for the given Services:
// "<clusterIP> <name>.<ns>.svc <name>.<ns>.svc.<domain>". Services without
// an IPv4 ClusterIP are skipped.
func HostsLines(services []*corev1.Service, clusterDomain string) []string {
	var out []string
	for _, s := range services {
		ip := s.Spec.ClusterIP
		if ip == "" || ip == corev1.ClusterIPNone || strings.Contains(ip, ":") {
			continue
		}
		short := s.Name + "." + s.Namespace + ".svc"
		out = append(out, fmt.Sprintf("%s %s %s.%s", ip, short, short, clusterDomain))
	}
	sort.Strings(out)
	return out
}

// RewriteHosts replaces the managed block in an /etc/hosts body (appending
// it if absent, removing it if lines is empty) and leaves every other line
// as it was.
func RewriteHosts(body []byte, lines []string) []byte {
	var kept []string
	in := false
	for _, l := range strings.SplitAfter(string(body), "\n") {
		trimmed := strings.TrimRight(l, "\n")
		switch {
		case trimmed == hostsBegin:
			in = true
			continue
		case trimmed == hostsEnd && in:
			in = false
			continue
		case in || l == "":
			continue
		}
		kept = append(kept, l)
	}
	var b bytes.Buffer
	for _, l := range kept {
		b.WriteString(l)
	}
	if len(lines) > 0 {
		if b.Len() > 0 && !bytes.HasSuffix(b.Bytes(), []byte("\n")) {
			b.WriteByte('\n')
		}
		b.WriteString(hostsBegin + "\n")
		for _, l := range lines {
			b.WriteString(l + "\n")
		}
		b.WriteString(hostsEnd + "\n")
	}
	return b.Bytes()
}

// SyncHosts rewrites path's managed block if it changed, atomically and
// keeping the file's mode.
func SyncHosts(path string, lines []string) (bool, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	next := RewriteHosts(body, lines)
	if bytes.Equal(body, next) {
		return false, nil
	}
	fi, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".aix-service-proxy-hosts-")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // renamed on success
	if _, err := tmp.Write(next); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Chmod(fi.Mode().Perm()); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	return true, os.Rename(tmp.Name(), path)
}
