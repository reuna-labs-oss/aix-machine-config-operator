// Command gwprobe exercises the AIX service gateway the way the AIX proxy
// does, from any machine: it authenticates with a node client certificate,
// resolves a name through cluster DNS over a tunnel, and checks that a
// destination outside the Service network is refused. hack/e2e/run.sh uses
// it, reaching the gateway through `oc port-forward`.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/reuna-labs/aix-machine-config-operator/pkg/svcgw"
)

func main() {
	gateway := flag.String("gateway", "127.0.0.1:18443", "gateway host:port")
	caFile := flag.String("ca", "", "service CA bundle (PEM) that signs the gateway certificate")
	certFile := flag.String("cert", "", "client certificate (PEM)")
	keyFile := flag.String("key", "", "client key (PEM); defaults to -cert")
	dnsIP := flag.String("dns", "", "cluster DNS ClusterIP")
	name := flag.String("name", "kubernetes.default.svc.cluster.local", "name to resolve")
	refuse := flag.String("refuse", "", "a destination outside the Service network that must be refused (ip:port)")
	expectRefusal := flag.Bool("expect-refused", false, "expect the gateway to refuse this client entirely")
	flag.Parse()

	if err := run(*gateway, *caFile, *certFile, *keyFile, *dnsIP, *name, *refuse, *expectRefusal); err != nil {
		fmt.Fprintln(os.Stderr, "FAIL:", err)
		os.Exit(1)
	}
}

func run(gateway, caFile, certFile, keyFile, dnsIP, name, refuse string, expectRefusal bool) error {
	if keyFile == "" {
		keyFile = certFile
	}
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return errors.New("no certificates in " + caFile)
	}
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return err
	}
	c := &svcgw.Client{
		Endpoints:   func() []string { return []string{gateway} },
		RootCAs:     func() *x509.CertPool { return pool },
		Certificate: func() (*tls.Certificate, error) { return &pair, nil },
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	dns, err := netip.ParseAddr(dnsIP)
	if err != nil {
		return fmt.Errorf("-dns: %w", err)
	}
	conn, err := c.Dial(ctx, netip.AddrPortFrom(dns, 53))
	if expectRefusal {
		if err == nil {
			conn.Close()
			return errors.New("gateway accepted a client it should have refused")
		}
		fmt.Println("ok: gateway refused the client:", err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("tunnel to %s:53: %w", dns, err)
	}
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := svcgw.WriteTCPMessage(conn, query(name)); err != nil {
		return err
	}
	resp, err := svcgw.ReadTCPMessage(conn)
	conn.Close()
	if err != nil {
		return fmt.Errorf("reading DNS answer: %w", err)
	}
	if len(resp) < 12 {
		return errors.New("short DNS answer")
	}
	rcode := resp[3] & 0x0f
	answers := binary.BigEndian.Uint16(resp[6:8])
	if rcode != 0 || answers == 0 {
		return fmt.Errorf("DNS answer for %s: rcode %d, %d answers", name, rcode, answers)
	}
	fmt.Printf("ok: resolved %s through the gateway (%d answers)\n", name, answers)

	if refuse != "" {
		dest, err := netip.ParseAddrPort(refuse)
		if err != nil {
			return fmt.Errorf("-refuse: %w", err)
		}
		conn, err := c.Dial(ctx, dest)
		var rej *svcgw.RejectedError
		switch {
		case err == nil:
			conn.Close()
			return fmt.Errorf("gateway tunnelled to %s, outside the Service network", dest)
		case errors.As(err, &rej):
			fmt.Printf("ok: gateway refused %s: %s\n", dest, rej.Reason)
		default:
			return fmt.Errorf("dialling %s: expected a refusal, got %w", dest, err)
		}
	}
	return nil
}

// query builds a recursive A query for name.
func query(name string) []byte {
	msg := []byte{0x12, 0x34, 0x01, 0x00, 0, 1, 0, 0, 0, 0, 0, 0}
	for _, label := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		msg = append(msg, byte(len(label)))
		msg = append(msg, label...)
	}
	return append(msg, 0, 0, 1, 0, 1)
}
