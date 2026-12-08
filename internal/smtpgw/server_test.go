package smtpgw

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"mailflare-imap-bridge/internal/jmap"
	"mailflare-imap-bridge/internal/mailflare"
)

type stubAccount struct {
	addr, pass string
	submitErr  error
	got        []byte
	gotID      string
}

func (a *stubAccount) Address() string { return a.addr }
func (a *stubAccount) Authorize(_ context.Context, user string, pw []byte) bool {
	return strings.EqualFold(user, a.addr) && string(pw) == a.pass
}
func (a *stubAccount) Submit(_ context.Context, raw []byte, id, _ string) (string, error) {
	a.got, a.gotID = raw, id
	return "sent1", a.submitErr
}

func selfSigned(t *testing.T) *tls.Config {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "localhost"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
}

// start serves smtpgw on an implicit-TLS listener and returns a connected client.
func start(t *testing.T, acct *stubAccount) *smtp.Client {
	t.Helper()
	cfg := selfSigned(t)
	srv := New(Options{Domain: "bridge.test", TLS: cfg, Directory: func(a string) (Account, bool) {
		if a == acct.addr {
			return acct, true
		}
		return nil, false
	}})
	l, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	c, err := smtp.DialTLS(l.Addr().String(), &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

type loginClient struct{ user, pass string }

func (l loginClient) Start() (string, []byte, error) { return "LOGIN", nil, nil }
func (l loginClient) Next(ch []byte) ([]byte, error) {
	switch strings.ToLower(string(ch)) {
	case "username:":
		return []byte(l.user), nil
	case "password:":
		return []byte(l.pass), nil
	}
	return nil, fmt.Errorf("unexpected challenge %q", ch)
}

func codeOf(err error) int {
	var se *smtp.SMTPError
	if errors.As(err, &se) {
		return se.Code
	}
	return 0
}

func TestAuthAndSend(t *testing.T) {
	acct := &stubAccount{addr: "alex@example.com", pass: "secret"}
	c := start(t, acct)

	// Not allowed before authenticating.
	if err := c.Mail("alex@example.com", nil); codeOf(err) != 502 {
		t.Fatalf("MAIL before AUTH: %v", err)
	}
	if err := c.Auth(sasl.NewPlainClient("", "alex@example.com", "wrong")); codeOf(err) != 535 {
		t.Fatalf("wrong password: %v", err)
	}
	if err := c.Auth(sasl.NewPlainClient("", "nobody@example.com", "secret")); codeOf(err) != 535 {
		t.Fatalf("unknown account: %v", err)
	}
	if err := c.Auth(loginClient{"ALEX@example.com", "secret"}); err != nil {
		t.Fatalf("LOGIN: %v", err)
	}

	// Another sender is refused; the right one works.
	if err := c.Mail("other@example.com", nil); codeOf(err) != 553 {
		t.Fatalf("foreign sender: %v", err)
	}
	msg := "From: alex@example.com\r\nTo: pat@example.org\r\nSubject: hi\r\n\r\nhello\r\n"
	if err := c.SendMail("alex@example.com", []string{"pat@example.org", "hidden@example.org"}, strings.NewReader(msg)); err != nil {
		t.Fatalf("send: %v", err)
	}
	got := string(acct.got)
	if !strings.Contains(got, "Bcc: hidden@example.org\r\n") || acct.gotID == "" || !strings.Contains(got, "Message-ID: "+acct.gotID) {
		t.Fatalf("submitted message:\n%s", got)
	}

	// A From header that isn't the account: 553, nothing submitted.
	acct.got = nil
	err := c.SendMail("alex@example.com", []string{"pat@example.org"}, strings.NewReader("From: boss@example.com\r\nTo: pat@example.org\r\n\r\nx\r\n"))
	if codeOf(err) != 553 || acct.got != nil {
		t.Fatalf("From header mismatch: %v (submitted %v)", err, acct.got != nil)
	}
}

func TestSubmitErrorCodes(t *testing.T) {
	acct := &stubAccount{addr: "alex@example.com", pass: "secret"}
	c := start(t, acct)
	if err := c.Auth(sasl.NewPlainClient("", "alex@example.com", "secret")); err != nil {
		t.Fatal(err)
	}
	msg := "From: alex@example.com\r\nTo: pat@example.org\r\n\r\nx\r\n"
	for _, tc := range []struct {
		err  error
		code int
	}{
		{&mailflare.SubmitError{Kind: mailflare.SubmitRefused, Msg: "recipient suppressed"}, 550},
		{&mailflare.SubmitError{Kind: mailflare.SubmitBadSender, Msg: "x"}, 553},
		{&mailflare.SubmitError{Kind: mailflare.SubmitTooLarge, Msg: "x"}, 552},
		{jmap.ErrUnauthorized, 454},
		{errors.New("connection refused"), 451},
		{fmt.Errorf("wrapped: %w", &mailflare.SubmitError{Kind: mailflare.SubmitTransient}), 451},
	} {
		acct.submitErr = tc.err
		if err := c.SendMail("alex@example.com", []string{"pat@example.org"}, strings.NewReader(msg)); codeOf(err) != tc.code {
			t.Errorf("%v: got %v, want %d", tc.err, err, tc.code)
		}
	}
}

func TestSizeLimit(t *testing.T) {
	acct := &stubAccount{addr: "alex@example.com", pass: "secret"}
	c := start(t, acct)
	if err := c.Auth(sasl.NewPlainClient("", "alex@example.com", "secret")); err != nil {
		t.Fatal(err)
	}
	big := "From: alex@example.com\r\nTo: pat@example.org\r\n\r\n" + strings.Repeat("x", MaxMessageBytes) + "\r\n"
	// The server answers 552 or drops the connection mid-upload; both stop the client.
	if err := c.SendMail("alex@example.com", []string{"pat@example.org"}, strings.NewReader(big)); err == nil || (codeOf(err) != 552 && codeOf(err) != 0) {
		t.Fatalf("oversize: %v", err)
	}
	if acct.got != nil {
		t.Fatal("oversize message reached Submit")
	}
}

// blockingAccount's Submit waits until released.
type blockingAccount struct {
	stubAccount
	entered, release chan struct{}
}

func (a *blockingAccount) Submit(ctx context.Context, raw []byte, id, key string) (string, error) {
	close(a.entered)
	<-a.release
	return a.stubAccount.Submit(ctx, raw, id, key)
}

// Shutting down while a message is being submitted: the client still gets its answer,
// and new messages are turned away with a temporary error.
func TestDrainWaitsForSubmission(t *testing.T) {
	acct := &blockingAccount{stubAccount: stubAccount{addr: "alex@example.com", pass: "secret"}, entered: make(chan struct{}), release: make(chan struct{})}
	cfg := selfSigned(t)
	srv := New(Options{Domain: "bridge.test", TLS: cfg, Directory: func(a string) (Account, bool) { return acct, a == acct.addr }})
	l, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(l)
	defer srv.Close()
	dial := func() *smtp.Client {
		c, err := smtp.DialTLS(l.Addr().String(), &tls.Config{InsecureSkipVerify: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Auth(sasl.NewPlainClient("", "alex@example.com", "secret")); err != nil {
			t.Fatal(err)
		}
		return c
	}
	msg := "From: alex@example.com\r\nTo: pat@example.org\r\nSubject: hi\r\n\r\nx\r\n"
	first, second := dial(), dial()
	sent := make(chan error, 1)
	go func() {
		sent <- first.SendMail("alex@example.com", []string{"pat@example.org"}, strings.NewReader(msg))
	}()
	<-acct.entered
	drained := make(chan error, 1)
	go func() { drained <- srv.Drain(context.Background()) }()
	// Draining: a new message gets 421 (wait until the drain flag is visible).
	deadline := time.Now().Add(5 * time.Second)
	var err2 error
	for {
		err2 = second.SendMail("alex@example.com", []string{"pat@example.org"}, strings.NewReader(msg))
		if codeOf(err2) == 421 || time.Now().After(deadline) {
			break
		}
		second.Close()
		second = dial()
	}
	if codeOf(err2) != 421 {
		t.Fatalf("message during shutdown: %v, want 421", err2)
	}
	select {
	case <-drained:
		t.Fatal("drain finished while a submission was running")
	default:
	}
	close(acct.release)
	if err := <-sent; err != nil {
		t.Fatalf("in-flight message: %v", err)
	}
	if err := <-drained; err != nil {
		t.Fatal(err)
	}
}
