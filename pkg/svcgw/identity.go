package svcgw

import (
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	nodeUserPrefix = "system:node:"
	nodesGroup     = "system:nodes"
)

// ErrNotANode is wrapped by NodeNameFromCert errors.
var ErrNotANode = errors.New("client certificate is not a node identity")

// NodeNameFromCert returns the node name of a kubelet client certificate:
// CN "system:node:<name>" with O "system:nodes", which is how the
// kube-apiserver's node authorizer recognises a kubelet. The certificate
// chain must already have been verified against the API server's client CA.
func NodeNameFromCert(cert *x509.Certificate) (string, error) {
	cn := cert.Subject.CommonName
	name, ok := strings.CutPrefix(cn, nodeUserPrefix)
	if !ok {
		return "", fmt.Errorf("%w: CN %q", ErrNotANode, cn)
	}
	if name == "" || len(name) > 253 || strings.ContainsFunc(name, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.')
	}) {
		return "", fmt.Errorf("%w: invalid node name in CN %q", ErrNotANode, cn)
	}
	if !slices.Contains(cert.Subject.Organization, nodesGroup) {
		return "", fmt.Errorf("%w: O %q does not include %s", ErrNotANode, cert.Subject.Organization, nodesGroup)
	}
	return name, nil
}
