// Package acmecert gets and renews the bridge's TLS certificate from Let's Encrypt
// (or another ACME CA) with the HTTP-01 challenge, using certmagic (the library Caddy
// is built on). Needs the domain to resolve to this machine and port 80 to reach
// the challenge listener (the container listens on HTTPPort; map host 80 to it).
package acmecert

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/caddyserver/certmagic"
)

type Options struct {
	Domain   string
	Email    string // optional: where Let's Encrypt sends expiry warnings
	DataDir  string // certificates and the ACME account live in DataDir/certmagic
	HTTPPort int    // where the HTTP-01 challenge listens inside the container
	Staging  bool   // Let's Encrypt's staging CA: untrusted certs, generous rate limits
	CA       string // override the CA directory URL (tests, other CAs)
	CARoot   string // PEM file with the root to trust for CA's own HTTPS (private CAs, Pebble)
	// AgreeTOS must be set by the operator: it accepts the CA's terms of service.
	AgreeTOS bool
}

// New starts managing the certificate for o.Domain and returns a TLS config for the
// IMAP and SMTP listeners. Issuance and renewal run in the background: until the
// first certificate is in place, handshakes fail (and the log says why).
func New(ctx context.Context, o Options) (*tls.Config, error) {
	o.Domain = strings.ToLower(strings.TrimSpace(o.Domain))
	switch {
	case o.Domain == "" || strings.ContainsAny(o.Domain, " /*") || !strings.Contains(o.Domain, "."):
		return nil, errors.New("acme: tls.acme_domain (BRIDGE_ACME_DOMAIN) must be a host name such as imap.example.com")
	case !o.AgreeTOS:
		return nil, errors.New("acme: set tls.acme_agree_tos = true in bridge.toml (or BRIDGE_ACME_AGREE_TOS=1) to accept the certificate authority's terms of service")
	}
	ca := certmagic.LetsEncryptProductionCA
	switch {
	case o.CA != "":
		ca = o.CA
	case o.Staging:
		ca = certmagic.LetsEncryptStagingCA
	}

	var cfg *certmagic.Config
	cache := certmagic.NewCache(certmagic.CacheOptions{
		GetConfigForCert: func(certmagic.Certificate) (*certmagic.Config, error) { return cfg, nil },
	})
	cfg = certmagic.New(cache, certmagic.Config{
		Storage:           &certmagic.FileStorage{Path: filepath.Join(o.DataDir, "certmagic")},
		DefaultServerName: o.Domain, // clients that connect without SNI still get the certificate
	})
	var roots *x509.CertPool
	if o.CARoot != "" {
		pem, err := os.ReadFile(o.CARoot)
		if err != nil {
			return nil, err
		}
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("acme: no certificate in %s", o.CARoot)
		}
	}
	cfg.Issuers = []certmagic.Issuer{certmagic.NewACMEIssuer(cfg, certmagic.ACMEIssuer{
		TrustedRoots:            roots,
		CA:                      ca,
		Email:                   o.Email,
		Agreed:                  true,
		DisableTLSALPNChallenge: true, // HTTP-01 only: port 443 isn't ours
		AltHTTPPort:             o.HTTPPort,
	})}
	if err := cfg.ManageAsync(ctx, []string{o.Domain}); err != nil {
		return nil, err
	}
	tc := cfg.TLSConfig()
	tc.NextProtos = nil // no h2/http1.1/acme-tls ALPN on mail ports
	return tc, nil
}
