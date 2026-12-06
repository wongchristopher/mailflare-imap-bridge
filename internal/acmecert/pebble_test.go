package acmecert

import (
	"context"
	"crypto/tls"
	"net"
	"os"
	"testing"
	"time"
)

// TestIssueWithPebble runs the whole HTTP-01 flow against a Pebble ACME test server.
// Skipped unless testclients/acme-pebble.sh has started one (PEBBLE_DIR and
// PEBBLE_DOMAIN set; the domain resolves to 127.0.0.1 and Pebble validates on :5002).
func TestIssueWithPebble(t *testing.T) {
	dir, domain := os.Getenv("PEBBLE_DIR"), os.Getenv("PEBBLE_DOMAIN")
	if dir == "" || domain == "" {
		t.Skip("no Pebble; run testclients/acme-pebble.sh")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tc, err := New(ctx, Options{
		Domain: domain, DataDir: t.TempDir(), HTTPPort: 5002, AgreeTOS: true,
		CA: "https://localhost:14000/dir", CARoot: dir + "/test/certs/pebble.minica.pem",
	})
	if err != nil {
		t.Fatal(err)
	}
	l, err := tls.Listen("tcp", "127.0.0.1:0", tc)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { c.(*tls.Conn).Handshake(); c.Close() }()
		}
	}()
	deadline := time.Now().Add(90 * time.Second)
	for {
		c, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", l.Addr().String(), &tls.Config{ServerName: domain, InsecureSkipVerify: true})
		if err == nil {
			state := c.ConnectionState()
			c.Close()
			leaf := state.PeerCertificates[0]
			if len(leaf.DNSNames) != 1 || leaf.DNSNames[0] != domain {
				t.Fatalf("certificate names %v, want %s", leaf.DNSNames, domain)
			}
			if leaf.Issuer.CommonName == leaf.Subject.CommonName {
				t.Fatal("self-signed certificate: no ACME issuance happened")
			}
			t.Logf("issued by %q for %v, valid until %s", leaf.Issuer.CommonName, leaf.DNSNames, leaf.NotAfter.Format(time.RFC3339))
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no certificate within 90 s: %v", err)
		}
		time.Sleep(2 * time.Second)
	}
}
