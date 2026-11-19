package svcgw

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
)

const (
	// OSLabel is the well-known node OS label.
	OSLabel = "kubernetes.io/os"

	// ClientCANamespace, ClientCAConfigMap and ClientCAKey locate the
	// kube-apiserver's client CA bundle, which signs kubelet client
	// certificates. The kube-system Role
	// extension-apiserver-authentication-reader grants read access to it.
	ClientCANamespace = "kube-system"
	ClientCAConfigMap = "extension-apiserver-authentication"
	ClientCAKey       = "client-ca-file"
)

// WatchConfigMapCA keeps b loaded from key of ConfigMap namespace/name. It
// returns once the informer has started; the returned function reports
// whether it has synced. A deleted or invalid ConfigMap leaves the last good
// bundle in place.
func WatchConfigMapCA(ctx context.Context, kube kubernetes.Interface, namespace, name, key string, b *CABundle) (cache.InformerSynced, error) {
	f := informers.NewSharedInformerFactoryWithOptions(kube, 0,
		informers.WithNamespace(namespace),
		informers.WithTweakListOptions(func(o *metav1.ListOptions) {
			o.FieldSelector = fields.OneTermEqualSelector("metadata.name", name).String()
		}))
	inf := f.Core().V1().ConfigMaps().Informer()
	load := func(obj interface{}) {
		cm, ok := obj.(*corev1.ConfigMap)
		if !ok || cm.Name != name {
			return
		}
		changed, err := b.SetPEM([]byte(cm.Data[key]))
		switch {
		case err != nil:
			klog.Errorf("CA bundle %s/%s[%s]: %v (keeping the previous bundle)", namespace, name, key, err)
		case changed:
			klog.Infof("loaded CA bundle from %s/%s[%s]", namespace, name, key)
		}
	}
	if _, err := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    load,
		UpdateFunc: func(_, o interface{}) { load(o) },
	}); err != nil {
		return nil, err
	}
	f.Start(ctx.Done())
	return inf.HasSynced, nil
}

// AIXNodes authorizes nodes that exist and carry kubernetes.io/os=aix.
type AIXNodes struct {
	lister corelisters.NodeLister
	// HasSynced reports whether the node cache has synced.
	HasSynced cache.InformerSynced
}

// WatchAIXNodes starts a node informer restricted to AIX nodes.
func WatchAIXNodes(ctx context.Context, kube kubernetes.Interface) *AIXNodes {
	f := informers.NewSharedInformerFactoryWithOptions(kube, 0,
		informers.WithTweakListOptions(func(o *metav1.ListOptions) { o.LabelSelector = OSLabel + "=aix" }))
	inf := f.Core().V1().Nodes()
	n := &AIXNodes{lister: inf.Lister(), HasSynced: inf.Informer().HasSynced}
	f.Start(ctx.Done())
	return n
}

// AuthorizeNode implements NodeAuthorizer.
func (n *AIXNodes) AuthorizeNode(name string) error {
	node, err := n.lister.Get(name)
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("node %q does not exist or is not labelled %s=aix", name, OSLabel)
	}
	if err != nil {
		return err
	}
	if node.Labels[OSLabel] != "aix" {
		return fmt.Errorf("node %q is not labelled %s=aix", name, OSLabel)
	}
	return nil
}
