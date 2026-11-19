package operator

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"slices"
	"sort"
	"strings"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/klog/v2"

	"github.com/reuna-labs/aix-machine-config-operator/pkg/nodestate"
)

// CSR approval for AIX nodes.
//
// OpenShift's cluster-machine-approver only approves kubelet certificates for
// nodes backed by a Machine object, so it leaves an AIX node's requests
// pending. WMCO solves the same problem for bring-your-own-host Windows nodes
// with its own approver driven by the windows-instances ConfigMap; this is the
// AIX equivalent, driven by the aix-instances ConfigMap.
//
// The trust argument:
//   - Which names may join, and which addresses each may put in its serving
//     certificate, comes only from aix-instances, which an administrator
//     writes. Nothing the node reports about itself (Node.status.addresses,
//     the CSR's own SANs) widens it.
//   - A first client certificate is approved only when the request comes from
//     the aix-node-bootstrapper service account and no Node of that name
//     exists yet. An existing node, Linux or AIX, can never be taken over with
//     the bootstrap token; re-joining a node means deleting its Node object.
//   - Renewals and serving certificates are approved only when requested by
//     the node itself (system:node:<name>), for an existing AIX node.
//   - Requests that fail a check are left pending, not denied, as the
//     machine-approver does: a Linux node's request is not ours to judge.

const (
	// InstancesConfigMap lists the AIX hosts allowed to join, in the operator
	// namespace. Each key is a node name; the value lists the IP addresses and
	// extra DNS names the node may put in its kubelet serving certificate,
	// separated by commas or white space.
	InstancesConfigMap = "aix-instances"
	// BootstrapServiceAccount is the identity AIX kubelets bootstrap with.
	BootstrapServiceAccount = "aix-node-bootstrapper"

	nodeUserPrefix = "system:node:"
	nodesGroup     = "system:nodes"
	approvedReason = "AMCOApproved"
)

// instance is one entry of the aix-instances ConfigMap.
type instance struct {
	ips map[string]bool
	dns map[string]bool
}

// parseInstances reads the aix-instances ConfigMap. Invalid entries are
// reported and skipped; the rest still apply.
func parseInstances(cm *corev1.ConfigMap) (map[string]instance, []string) {
	out := map[string]instance{}
	var problems []string
	if cm == nil {
		return out, nil
	}
	for name, value := range cm.Data {
		if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 || strings.ToLower(name) != name {
			problems = append(problems, fmt.Sprintf("%s: not a valid node name", name))
			continue
		}
		inst := instance{ips: map[string]bool{}, dns: map[string]bool{name: true}}
		ok := true
		for _, f := range strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' }) {
			if ip := net.ParseIP(f); ip != nil {
				inst.ips[ip.String()] = true
				continue
			}
			if errs := validation.IsDNS1123Subdomain(f); len(errs) == 0 {
				inst.dns[f] = true
				continue
			}
			problems = append(problems, fmt.Sprintf("%s: %q is neither an IP address nor a DNS name", name, f))
			ok = false
		}
		if ok {
			out[name] = inst
		}
	}
	sort.Strings(problems)
	return out, problems
}

// csrDecision is the outcome of checking one CSR.
type csrDecision struct {
	approve bool
	// ours is true when the request names an AIX instance, so a refusal is
	// worth logging; requests for other nodes are silently left alone.
	ours   bool
	reason string
}

func skip(reason string) csrDecision { return csrDecision{reason: reason} }
func refuse(format string, a ...any) csrDecision {
	return csrDecision{ours: true, reason: fmt.Sprintf(format, a...)}
}

// decideCSR decides whether AMCO approves csr. getNode returns nil when the
// node does not exist.
func decideCSR(csr *certificatesv1.CertificateSigningRequest, instances map[string]instance, bootstrapUser string, getNode func(string) *corev1.Node) csrDecision {
	signer := csr.Spec.SignerName
	if signer != certificatesv1.KubeAPIServerClientKubeletSignerName && signer != certificatesv1.KubeletServingSignerName {
		return skip("not a kubelet signer")
	}
	req, err := parseCSR(csr.Spec.Request)
	if err != nil {
		return skip(err.Error())
	}
	name, found := strings.CutPrefix(req.Subject.CommonName, nodeUserPrefix)
	if !found || name == "" {
		return skip("common name is not system:node:<name>")
	}
	inst, listed := instances[name]
	if !listed {
		return skip("node " + name + " is not in " + InstancesConfigMap)
	}
	if !slices.Equal(req.Subject.Organization, []string{nodesGroup}) {
		return refuse("organization must be exactly [%s], got %v", nodesGroup, req.Subject.Organization)
	}
	if len(req.Subject.OrganizationalUnit)+len(req.Subject.Country)+len(req.Subject.Locality)+len(req.Subject.Province)+
		len(req.Subject.StreetAddress)+len(req.Subject.PostalCode) > 0 || req.Subject.SerialNumber != "" {
		return refuse("subject carries fields other than CN and O")
	}
	if len(req.EmailAddresses)+len(req.URIs) > 0 {
		return refuse("email and URI SANs are not allowed")
	}
	if err := req.CheckSignature(); err != nil {
		return refuse("signature check failed: %v", err)
	}
	node := getNode(name)
	fromNode := csr.Spec.Username == nodeUserPrefix+name && slices.Contains(csr.Spec.Groups, nodesGroup)

	switch signer {
	case certificatesv1.KubeAPIServerClientKubeletSignerName:
		if err := checkUsages(csr.Spec.Usages, certificatesv1.UsageClientAuth); err != nil {
			return refuse("%v", err)
		}
		if len(req.DNSNames)+len(req.IPAddresses) > 0 {
			return refuse("a client certificate request may not carry SANs")
		}
		switch {
		case csr.Spec.Username == bootstrapUser:
			if node != nil {
				return refuse("node %s already exists; a bootstrap request may only create a new node (delete the Node object to re-join it)", name)
			}
		case fromNode:
			if node == nil || !nodestate.IsAIX(node) {
				return refuse("renewal for %s, which is not an existing AIX node", name)
			}
		default:
			return refuse("client certificate for %s requested by %q, not by %s or the node itself", name, csr.Spec.Username, bootstrapUser)
		}
	case certificatesv1.KubeletServingSignerName:
		if err := checkUsages(csr.Spec.Usages, certificatesv1.UsageServerAuth); err != nil {
			return refuse("%v", err)
		}
		if !fromNode {
			return refuse("serving certificate for %s requested by %q, not by the node itself", name, csr.Spec.Username)
		}
		if node == nil || !nodestate.IsAIX(node) {
			return refuse("serving certificate for %s, which is not an existing AIX node", name)
		}
		if len(req.DNSNames)+len(req.IPAddresses) == 0 {
			return refuse("serving certificate request has no SANs")
		}
		for _, d := range req.DNSNames {
			if !inst.dns[d] {
				return refuse("DNS name %q is not listed for %s in %s", d, name, InstancesConfigMap)
			}
		}
		for _, ip := range req.IPAddresses {
			if !inst.ips[ip.String()] {
				return refuse("IP address %s is not listed for %s in %s", ip, name, InstancesConfigMap)
			}
		}
	}
	return csrDecision{approve: true, ours: true, reason: fmt.Sprintf("AIX node %s is listed in %s", name, InstancesConfigMap)}
}

// checkUsages requires the given extended usage and allows only digital
// signature and key encipherment besides it, as the kubelet requests.
func checkUsages(usages []certificatesv1.KeyUsage, required certificatesv1.KeyUsage) error {
	if !slices.Contains(usages, required) {
		return fmt.Errorf("usages %v do not include %q", usages, required)
	}
	for _, u := range usages {
		switch u {
		case required, certificatesv1.UsageDigitalSignature, certificatesv1.UsageKeyEncipherment:
		default:
			return fmt.Errorf("usage %q is not allowed", u)
		}
	}
	return nil
}

func parseCSR(data []byte) (*x509.CertificateRequest, error) {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		return nil, fmt.Errorf("request is not a PEM certificate request")
	}
	return x509.ParseCertificateRequest(block.Bytes)
}

func csrFinished(csr *certificatesv1.CertificateSigningRequest) bool {
	if len(csr.Status.Certificate) > 0 {
		return true
	}
	for _, c := range csr.Status.Conditions {
		if c.Type == certificatesv1.CertificateApproved || c.Type == certificatesv1.CertificateDenied || c.Type == certificatesv1.CertificateFailed {
			return true
		}
	}
	return false
}

func (o *Operator) bootstrapUser() string {
	return "system:serviceaccount:" + o.cfg.Namespace + ":" + BootstrapServiceAccount
}

func (o *Operator) instances() map[string]instance {
	cm, err := o.cmLister.Get(InstancesConfigMap)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			klog.Errorf("reading %s: %v", InstancesConfigMap, err)
		}
		return nil
	}
	inst, problems := parseInstances(cm)
	for _, p := range problems {
		klog.Warningf("%s: ignoring entry %s", InstancesConfigMap, p)
	}
	return inst
}

// syncCSR approves one CSR if it is an AIX node's.
func (o *Operator) syncCSR(ctx context.Context, name string) (time.Duration, error) {
	csr, err := o.csrLister.Get(name)
	if apierrors.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if csrFinished(csr) {
		return 0, nil
	}
	getNode := func(n string) *corev1.Node {
		node, err := o.nodeLister.Get(n)
		if err != nil {
			return nil
		}
		return node
	}
	d := decideCSR(csr, o.instances(), o.bootstrapUser(), getNode)
	if !d.approve {
		if d.ours {
			klog.Warningf("leaving CSR %s pending: %s", csr.Name, d.reason)
		} else {
			klog.V(4).Infof("ignoring CSR %s: %s", csr.Name, d.reason)
		}
		return 0, nil
	}
	csr = csr.DeepCopy()
	csr.Status.Conditions = append(csr.Status.Conditions, certificatesv1.CertificateSigningRequestCondition{
		Type:           certificatesv1.CertificateApproved,
		Status:         corev1.ConditionTrue,
		Reason:         approvedReason,
		Message:        "Approved by the AIX Machine Config Operator: " + d.reason,
		LastUpdateTime: metav1.Now(),
	})
	if _, err := o.kube.CertificatesV1().CertificateSigningRequests().UpdateApproval(ctx, csr.Name, csr, metav1.UpdateOptions{}); err != nil {
		if apierrors.IsNotFound(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("approving CSR %s: %w", csr.Name, err)
	}
	klog.Infof("approved CSR %s (%s): %s", csr.Name, csr.Spec.SignerName, d.reason)
	return 0, nil
}

// enqueuePendingCSRs re-checks every pending CSR, e.g. after aix-instances
// changed or an AIX node registered.
func (o *Operator) enqueuePendingCSRs() {
	if o.csrLister == nil {
		return
	}
	csrs, err := o.csrLister.List(everything)
	if err != nil {
		return
	}
	for _, c := range csrs {
		if !csrFinished(c) {
			o.csrQueue.Add(c.Name)
		}
	}
}
