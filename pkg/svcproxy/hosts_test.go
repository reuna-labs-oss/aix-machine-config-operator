package svcproxy

import (
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func hostsSvc(ns, name, ip string) *corev1.Service {
	return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Spec: corev1.ServiceSpec{ClusterIP: ip}}
}

func TestHostsLines(t *testing.T) {
	got := HostsLines([]*corev1.Service{
		hostsSvc("openshift-image-registry", "image-registry", "172.30.14.2"),
		hostsSvc("x", "headless", "None"),
		hostsSvc("x", "v6", "fd02::5"),
	}, "cluster.local")
	want := "172.30.14.2 image-registry.openshift-image-registry.svc image-registry.openshift-image-registry.svc.cluster.local"
	if len(got) != 1 || got[0] != want {
		t.Fatalf("got %q", got)
	}
}

func TestRewriteHosts(t *testing.T) {
	orig := "127.0.0.1 loopback localhost\n10.0.0.1 db\n"
	lines := []string{"172.30.14.2 a.b.svc a.b.svc.cluster.local"}
	once := string(RewriteHosts([]byte(orig), lines))
	want := orig + hostsBegin + "\n" + lines[0] + "\n" + hostsEnd + "\n"
	if once != want {
		t.Fatalf("first write:\n%s", once)
	}
	if twice := string(RewriteHosts([]byte(once), lines)); twice != once {
		t.Fatalf("not idempotent:\n%s", twice)
	}
	changed := string(RewriteHosts([]byte(once), []string{"172.30.9.9 a.b.svc a.b.svc.cluster.local"}))
	if changed != orig+hostsBegin+"\n172.30.9.9 a.b.svc a.b.svc.cluster.local\n"+hostsEnd+"\n" {
		t.Fatalf("update:\n%s", changed)
	}
	if removed := string(RewriteHosts([]byte(once), nil)); removed != orig {
		t.Fatalf("removal left:\n%q", removed)
	}
	// A file without a trailing newline keeps its last line intact.
	if got := string(RewriteHosts([]byte("10.0.0.1 db"), lines)); got != "10.0.0.1 db\n"+hostsBegin+"\n"+lines[0]+"\n"+hostsEnd+"\n" {
		t.Fatalf("no trailing newline:\n%q", got)
	}
}

func TestSyncHosts(t *testing.T) {
	p := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(p, []byte("127.0.0.1 localhost\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	lines := []string{"172.30.14.2 r.ns.svc r.ns.svc.cluster.local"}
	if changed, err := SyncHosts(p, lines); err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if changed, err := SyncHosts(p, lines); err != nil || changed {
		t.Fatalf("second sync changed=%v err=%v", changed, err)
	}
	fi, _ := os.Stat(p)
	if fi.Mode().Perm() != 0o644 {
		t.Fatalf("mode %o", fi.Mode().Perm())
	}
}
