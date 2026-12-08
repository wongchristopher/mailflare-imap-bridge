package tlsfiles

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// pair writes a fresh self-signed certificate and key; it returns the PEM bytes and
// the certificate's serial number.
func pair(t *testing.T, serial int64) (certPEM, keyPEM []byte) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "bridge.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kder, _ := x509.MarshalECPrivateKey(key)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder})
}

func write(t *testing.T, path string, data []byte, mtime time.Time) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func serving(t *testing.T, l *Loader) int64 {
	t.Helper()
	c, err := l.GetCertificate(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	return leaf.SerialNumber.Int64()
}

// A renewal (certbot, Caddy, acme.sh writing new files) is served without a restart;
// one written in two steps (certificate first, key later) never breaks TLS: the old pair
// stays until both files match.
func TestRenewal(t *testing.T) {
	dir := t.TempDir()
	cf, kf := filepath.Join(dir, "fullchain.pem"), filepath.Join(dir, "privkey.pem")
	t0 := time.Now().Add(-time.Hour)
	c1, k1 := pair(t, 1)
	write(t, cf, c1, t0)
	write(t, kf, k1, t0)
	l, err := New(cf, kf, 0)
	if err != nil {
		t.Fatal(err)
	}
	if s := serving(t, l); s != 1 {
		t.Fatalf("serving %d", s)
	}
	// Half-written renewal: new certificate, old key.
	c2, k2 := pair(t, 2)
	write(t, cf, c2, t0.Add(time.Minute))
	if s := serving(t, l); s != 1 {
		t.Fatalf("mismatched pair: serving %d, want the old one", s)
	}
	// The key arrives: the new pair is served.
	write(t, kf, k2, t0.Add(2*time.Minute))
	if s := serving(t, l); s != 2 {
		t.Fatalf("after the renewal: serving %d", s)
	}
	// A garbled file keeps the current pair.
	write(t, cf, []byte("not a certificate"), t0.Add(3*time.Minute))
	if s := serving(t, l); s != 2 {
		t.Fatalf("garbled file: serving %d", s)
	}
	// A file being replaced (briefly missing) keeps the current pair.
	os.Remove(cf)
	if s := serving(t, l); s != 2 {
		t.Fatalf("missing file: serving %d", s)
	}
	// A second renewal is picked up as well.
	c3, k3 := pair(t, 3)
	write(t, cf, c3, t0.Add(4*time.Minute))
	write(t, kf, k3, t0.Add(4*time.Minute))
	if s := serving(t, l); s != 3 {
		t.Fatalf("after a second renewal: serving %d", s)
	}
	// Files copied in with their original times kept (cp -p, rsync -t) can be older
	// than the pair in use: they are new files all the same.
	c4, k4 := pair(t, 4)
	write(t, cf, c4, t0.Add(-time.Hour))
	write(t, kf, k4, t0.Add(-time.Hour))
	if s := serving(t, l); s != 4 {
		t.Fatalf("renewal with older file times: serving %d", s)
	}
}

// Files are re-checked at most once per interval (GetCertificate runs per handshake).
func TestCheckInterval(t *testing.T) {
	dir := t.TempDir()
	cf, kf := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	t0 := time.Now().Add(-time.Hour)
	c1, k1 := pair(t, 1)
	write(t, cf, c1, t0)
	write(t, kf, k1, t0)
	l, err := New(cf, kf, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	serving(t, l) // starts the interval
	c2, k2 := pair(t, 2)
	write(t, cf, c2, t0.Add(time.Minute))
	write(t, kf, k2, t0.Add(time.Minute))
	if s := serving(t, l); s != 1 {
		t.Fatalf("re-checked within the interval: serving %d", s)
	}
	l.mu.Lock()
	l.checked = time.Now().Add(-2 * time.Hour)
	l.mu.Unlock()
	if s := serving(t, l); s != 2 {
		t.Fatalf("not re-checked after the interval: serving %d", s)
	}
}

// Bad files fail at startup, not at the first handshake.
func TestBadFilesAtStart(t *testing.T) {
	dir := t.TempDir()
	c1, k1 := pair(t, 1)
	_, k2 := pair(t, 2)
	cf, kf, kf2 := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem"), filepath.Join(dir, "k2.pem")
	write(t, cf, c1, time.Now())
	write(t, kf, k1, time.Now())
	write(t, kf2, k2, time.Now())
	for name, files := range map[string][2]string{
		"missing cert": {filepath.Join(dir, "nope"), kf},
		"missing key":  {cf, filepath.Join(dir, "nope")},
		"wrong key":    {cf, kf2},
	} {
		if _, err := New(files[0], files[1], time.Hour); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	l, err := New(cf, kf, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if cfg := l.Config(); cfg.MinVersion != tls.VersionTLS12 || cfg.GetCertificate == nil {
		t.Fatalf("config: %+v", cfg)
	}
}
