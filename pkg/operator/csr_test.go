package operator

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"net"
	"strings"
	"testing"

	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/reuna-labs/aix-machine-config-operator/pkg/nodestate"
)

const testBootstrapUser = "system:serviceaccount:aix-machine-config-operator:aix-node-bootstrapper"

type csrOpts struct {
	cn, org  string
	ou       string
	dns      []string
	ips      []string
	user     string
	groups   []string
	signer   string
	usages   []certificatesv1.KeyUsage
	tamper   bool
	nonCSRPE bool
}

func makeCSR(t *testing.T, o csrOpts) *certificatesv1.CertificateSigningRequest {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.CertificateRequest{Subject: pkix.Name{CommonName: o.cn}, DNSNames: o.dns}
	if o.org != "" {
		tmpl.Subject.Organization = []string{o.org}
	}
	if o.ou != "" {
		tmpl.Subject.OrganizationalUnit = []string{o.ou}
	}
	for _, ip := range o.ips {
		tmpl.IPAddresses = append(tmpl.IPAddresses, net.ParseIP(ip))
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, tmpl, key)
	if err != nil {
		t.Fatal(err)
	}
	if o.tamper {
		der[len(der)-3] ^= 0xff
	}
	typ := "CERTIFICATE REQUEST"
	if o.nonCSRPE {
		typ = "CERTIFICATE"
	}
	return &certificatesv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "csr-test"},
		Spec: certificatesv1.CertificateSigningRequestSpec{
			Request:    pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}),
			SignerName: o.signer,
			Usages:     o.usages,
			Username:   o.user,
			Groups:     o.groups,
		},
	}
}

func clientCSR(user string) csrOpts {
	return csrOpts{
		cn: "system:node:aix1", org: "system:nodes", user: user,
		signer: certificatesv1.KubeAPIServerClientKubeletSignerName,
		usages: []certificatesv1.KeyUsage{certificatesv1.UsageDigitalSignature, certificatesv1.UsageClientAuth},
	}
}

func servingCSR() csrOpts {
	return csrOpts{
		cn: "system:node:aix1", org: "system:nodes",
		user: "system:node:aix1", groups: []string{"system:nodes", "system:authenticated"},
		signer: certificatesv1.KubeletServingSignerName,
		usages: []certificatesv1.KeyUsage{certificatesv1.UsageDigitalSignature, certificatesv1.UsageKeyEncipherment, certificatesv1.UsageServerAuth},
		dns:    []string{"aix1"}, ips: []string{"10.0.0.5"},
	}
}

func csrAIXNode(name string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{nodestate.OSLabel: nodestate.OSAIX}}}
}

func csrLinuxNode(name string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{nodestate.OSLabel: "linux"}}}
}

func TestParseInstances(t *testing.T) {
	cm := &corev1.ConfigMap{Data: map[string]string{
		"aix1":    "10.0.0.5, aix1.example.com\n2001:db8::5",
		"aix2":    "",
		"Bad_Key": "10.0.0.9",
		"aix3":    "10.0.0.7 not_a_name!",
	}}
	inst, problems := parseInstances(cm)
	if len(inst) != 2 {
		t.Fatalf("got instances %v, want aix1 and aix2", inst)
	}
	a := inst["aix1"]
	if !a.ips["10.0.0.5"] || !a.ips["2001:db8::5"] || !a.dns["aix1.example.com"] || !a.dns["aix1"] {
		t.Errorf("aix1 parsed wrongly: %+v", a)
	}
	if len(problems) != 2 {
		t.Errorf("got problems %v, want two (Bad_Key, aix3)", problems)
	}
}

func TestDecideCSR(t *testing.T) {
	instances := map[string]instance{
		"aix1":   {ips: map[string]bool{"10.0.0.5": true}, dns: map[string]bool{"aix1": true, "aix1.example.com": true}},
		"linux1": {ips: map[string]bool{}, dns: map[string]bool{"linux1": true}},
	}
	nodes := func(ns ...*corev1.Node) func(string) *corev1.Node {
		return func(name string) *corev1.Node {
			for _, n := range ns {
				if n.Name == name {
					return n
				}
			}
			return nil
		}
	}

	tests := []struct {
		name    string
		opts    func() csrOpts
		nodes   func(string) *corev1.Node
		approve bool
		ours    bool
		reason  string
	}{
		{
			name:    "bootstrap client cert for a new listed node",
			opts:    func() csrOpts { return clientCSR(testBootstrapUser) },
			nodes:   nodes(),
			approve: true, ours: true,
		},
		{
			name:   "bootstrap may not take over an existing AIX node",
			opts:   func() csrOpts { return clientCSR(testBootstrapUser) },
			nodes:  nodes(csrAIXNode("aix1")),
			ours:   true,
			reason: "already exists",
		},
		{
			name: "bootstrap may not take over a Linux node even if listed",
			opts: func() csrOpts {
				o := clientCSR(testBootstrapUser)
				o.cn = "system:node:linux1"
				return o
			},
			nodes:  nodes(csrLinuxNode("linux1")),
			ours:   true,
			reason: "already exists",
		},
		{
			name: "renewal by the node itself",
			opts: func() csrOpts {
				o := clientCSR("system:node:aix1")
				o.groups = []string{"system:nodes"}
				return o
			},
			nodes:   nodes(csrAIXNode("aix1")),
			approve: true, ours: true,
		},
		{
			name: "renewal for a node that is not AIX",
			opts: func() csrOpts {
				o := clientCSR("system:node:linux1")
				o.cn = "system:node:linux1"
				o.groups = []string{"system:nodes"}
				return o
			},
			nodes:  nodes(csrLinuxNode("linux1")),
			ours:   true,
			reason: "not an existing AIX node",
		},
		{
			name:   "client cert requested by some other identity",
			opts:   func() csrOpts { return clientCSR("system:serviceaccount:default:builder") },
			nodes:  nodes(),
			ours:   true,
			reason: "not by",
		},
		{
			name: "unlisted node is skipped silently",
			opts: func() csrOpts {
				o := clientCSR(testBootstrapUser)
				o.cn = "system:node:aix9"
				return o
			},
			nodes:  nodes(),
			reason: "not in aix-instances",
		},
		{
			name: "wrong organization",
			opts: func() csrOpts {
				o := clientCSR(testBootstrapUser)
				o.org = "system:masters"
				return o
			},
			nodes:  nodes(),
			ours:   true,
			reason: "organization",
		},
		{
			name: "extra subject fields",
			opts: func() csrOpts {
				o := clientCSR(testBootstrapUser)
				o.ou = "x"
				return o
			},
			nodes:  nodes(),
			ours:   true,
			reason: "subject",
		},
		{
			name: "client cert with SANs",
			opts: func() csrOpts {
				o := clientCSR(testBootstrapUser)
				o.dns = []string{"aix1"}
				return o
			},
			nodes:  nodes(),
			ours:   true,
			reason: "SANs",
		},
		{
			name: "client cert asking for server auth too",
			opts: func() csrOpts {
				o := clientCSR(testBootstrapUser)
				o.usages = append(o.usages, certificatesv1.UsageServerAuth)
				return o
			},
			nodes:  nodes(),
			ours:   true,
			reason: "not allowed",
		},
		{
			name: "bad signature",
			opts: func() csrOpts {
				o := clientCSR(testBootstrapUser)
				o.tamper = true
				return o
			},
			nodes:  nodes(),
			reason: "", // tampering may break parsing (skip) or the signature (refuse)
		},
		{
			name:    "serving cert with listed SANs",
			opts:    servingCSR,
			nodes:   nodes(csrAIXNode("aix1")),
			approve: true, ours: true,
		},
		{
			name: "serving cert with an unlisted IP",
			opts: func() csrOpts {
				o := servingCSR()
				o.ips = append(o.ips, "10.9.9.9")
				return o
			},
			nodes:  nodes(csrAIXNode("aix1")),
			ours:   true,
			reason: "10.9.9.9",
		},
		{
			name: "serving cert with an unlisted DNS name",
			opts: func() csrOpts {
				o := servingCSR()
				o.dns = []string{"api.example.com"}
				return o
			},
			nodes:  nodes(csrAIXNode("aix1")),
			ours:   true,
			reason: "api.example.com",
		},
		{
			name: "serving cert requested by the bootstrapper",
			opts: func() csrOpts {
				o := servingCSR()
				o.user = testBootstrapUser
				o.groups = nil
				return o
			},
			nodes:  nodes(csrAIXNode("aix1")),
			ours:   true,
			reason: "not by the node itself",
		},
		{
			name:   "serving cert before the node exists",
			opts:   servingCSR,
			nodes:  nodes(),
			ours:   true,
			reason: "not an existing AIX node",
		},
		{
			name: "other signers are skipped",
			opts: func() csrOpts {
				o := servingCSR()
				o.signer = "example.com/other"
				return o
			},
			nodes:  nodes(csrAIXNode("aix1")),
			reason: "not a kubelet signer",
		},
		{
			name: "not a PEM certificate request",
			opts: func() csrOpts {
				o := clientCSR(testBootstrapUser)
				o.nonCSRPE = true
				return o
			},
			nodes:  nodes(),
			reason: "PEM",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := decideCSR(makeCSR(t, tt.opts()), instances, testBootstrapUser, tt.nodes)
			if d.approve != tt.approve {
				t.Fatalf("approve = %v, want %v (reason %q)", d.approve, tt.approve, d.reason)
			}
			if tt.reason != "" && !strings.Contains(d.reason, tt.reason) {
				t.Errorf("reason %q does not mention %q", d.reason, tt.reason)
			}
			if tt.reason != "" && d.ours != tt.ours {
				t.Errorf("ours = %v, want %v", d.ours, tt.ours)
			}
		})
	}
}

func TestCSRFinished(t *testing.T) {
	csr := &certificatesv1.CertificateSigningRequest{}
	if csrFinished(csr) {
		t.Error("a fresh CSR is not finished")
	}
	csr.Status.Conditions = []certificatesv1.CertificateSigningRequestCondition{{Type: certificatesv1.CertificateDenied}}
	if !csrFinished(csr) {
		t.Error("a denied CSR is finished")
	}
}
