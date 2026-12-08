// Package tlsfiles serves a certificate from PEM files and picks up renewals
// (certbot, Caddy or acme.sh writing new files) without a restart.
package tlsfiles

import (
	"crypto/tls"
	"os"
	"sync"
	"time"
)

type Loader struct {
	certFile, keyFile string
	every             time.Duration

	mu      sync.Mutex
	cert    *tls.Certificate
	stamp   time.Time
	checked time.Time
}

// New loads the pair once (so a bad path fails at startup) and re-checks the files'
// modification times at most every interval.
func New(certFile, keyFile string, every time.Duration) (*Loader, error) {
	l := &Loader{certFile: certFile, keyFile: keyFile, every: every}
	if err := l.load(); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *Loader) load() error {
	pair, err := tls.LoadX509KeyPair(l.certFile, l.keyFile)
	if err != nil {
		return err
	}
	l.cert, l.stamp = &pair, l.modTime()
	return nil
}

func (l *Loader) modTime() time.Time {
	var newest time.Time
	for _, f := range []string{l.certFile, l.keyFile} {
		if fi, err := os.Stat(f); err == nil && fi.ModTime().After(newest) {
			newest = fi.ModTime()
		}
	}
	return newest
}

// GetCertificate is for tls.Config. A failed reload keeps serving the old pair.
func (l *Loader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if time.Since(l.checked) >= l.every {
		l.checked = time.Now()
		// Any change of time, not only a newer one: a renewal copied in with its
		// original times kept (cp -p, rsync -t) can be older than the pair in use.
		if !l.modTime().Equal(l.stamp) {
			_ = l.load()
		}
	}
	return l.cert, nil
}

// Config is a server tls.Config using the loader.
func (l *Loader) Config() *tls.Config {
	return &tls.Config{GetCertificate: l.GetCertificate, MinVersion: tls.VersionTLS12}
}
