package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func pullSecret(data string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: PullSecretNamespace, Name: PullSecretName},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(data)},
	}
}

func TestSyncPullSecret(t *testing.T) {
	root := t.TempDir()
	const v1 = `{"auths":{"quay.io":{"auth":"eDp5"}}}`
	kube := fake.NewSimpleClientset(pullSecret(v1))
	a := &Agent{Host: Host{Root: root}, Kube: kube}
	ctx := context.Background()

	written, err := a.syncPullSecret(ctx)
	if err != nil || !written {
		t.Fatalf("first sync: written=%v err=%v", written, err)
	}
	p := filepath.Join(root, PullSecretPath)
	got, _ := os.ReadFile(p)
	if string(got) != v1 {
		t.Fatalf("file = %q", got)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", fi.Mode().Perm())
	}

	if written, err := a.syncPullSecret(ctx); err != nil || written {
		t.Fatalf("unchanged sync: written=%v err=%v", written, err)
	}

	// A loosened mode is put back.
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if written, err := a.syncPullSecret(ctx); err != nil || !written {
		t.Fatalf("mode repair: written=%v err=%v", written, err)
	}

	const v2 = `{"auths":{"quay.io":{"auth":"eDp6"}}}`
	if _, err := kube.CoreV1().Secrets(PullSecretNamespace).Update(ctx, pullSecret(v2), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if written, err := a.syncPullSecret(ctx); err != nil || !written {
		t.Fatalf("changed sync: written=%v err=%v", written, err)
	}
	got, _ = os.ReadFile(p)
	if string(got) != v2 {
		t.Fatalf("file = %q", got)
	}
}

func TestWritePullSecretRejectsGarbage(t *testing.T) {
	h := Host{Root: t.TempDir()}
	for _, data := range []string{"", "not json", `{"credsStore":"x"}`} {
		if _, err := h.WritePullSecret(pullSecret(data)); err == nil {
			t.Errorf("accepted %q", data)
		}
	}
	if _, err := os.Stat(filepath.Join(h.Root, PullSecretPath)); err == nil {
		t.Error("wrote a file for an invalid secret")
	}
}
