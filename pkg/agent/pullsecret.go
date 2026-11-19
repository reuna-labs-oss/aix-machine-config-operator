package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
)

// The cluster's global pull secret, which the stock MCO writes to every RHCOS
// node as /var/lib/kubelet/config.json. The kubelet reads it from its root
// directory and hands the credentials to containerd with each pull.
//
// It is synced outside the rendered config on purpose: rendered configs are
// ConfigMaps, and credentials do not belong in one. The agent reads the
// Secret directly (manifests/03-agent-rbac.yaml grants get on that one
// Secret) and applies changes live, as the MCO does for pull-secret updates.
const (
	PullSecretNamespace = "openshift-config"
	PullSecretName      = "pull-secret"
	PullSecretPath      = "/var/lib/kubelet/config.json"
)

// syncPullSecret writes the global pull secret to PullSecretPath when it
// differs. It reports whether the file was written.
func (a *Agent) syncPullSecret(ctx context.Context) (bool, error) {
	s, err := a.Kube.CoreV1().Secrets(PullSecretNamespace).Get(ctx, PullSecretName, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("reading %s/%s: %w", PullSecretNamespace, PullSecretName, err)
	}
	return a.Host.WritePullSecret(s)
}

// WritePullSecret validates the Secret and writes its .dockerconfigjson to
// PullSecretPath (mode 0600) if the file's contents differ.
func (h Host) WritePullSecret(s *corev1.Secret) (bool, error) {
	data := s.Data[corev1.DockerConfigJsonKey]
	if len(data) == 0 {
		return false, fmt.Errorf("secret %s/%s has no %s", s.Namespace, s.Name, corev1.DockerConfigJsonKey)
	}
	var probe struct {
		Auths map[string]json.RawMessage `json:"auths"`
	}
	if err := json.Unmarshal(data, &probe); err != nil || probe.Auths == nil {
		return false, fmt.Errorf("secret %s/%s: %s is not a docker config with an auths map", s.Namespace, s.Name, corev1.DockerConfigJsonKey)
	}
	cur, err := os.ReadFile(h.path(PullSecretPath))
	if err == nil && bytes.Equal(cur, data) {
		if fi, err := os.Stat(h.path(PullSecretPath)); err == nil && fi.Mode().Perm() == 0o600 {
			return false, nil
		}
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if err := h.writeFile(PullSecretPath, data, 0o600); err != nil {
		return false, err
	}
	return true, nil
}

// pullSecretLoop keeps the pull secret current until ctx is done. A missing
// permission (manifests from an older AMCO) is reported once, not every
// interval.
func (a *Agent) pullSecretLoop(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	warnedForbidden := false
	for {
		written, err := a.syncPullSecret(ctx)
		switch {
		case err == nil:
			warnedForbidden = false
			if written {
				klog.Infof("wrote the cluster pull secret to %s", PullSecretPath)
			}
		case apierrors.IsForbidden(err):
			if !warnedForbidden {
				klog.Warningf("not syncing the pull secret: %v (apply manifests/03-agent-rbac.yaml from this AMCO version)", err)
				warnedForbidden = true
			}
		default:
			klog.Errorf("syncing the pull secret: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
