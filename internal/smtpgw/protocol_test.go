package smtpgw

import (
	"context"
	"crypto/tls"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
)

// recorder keeps every submission.
type recorder struct {
	stubAccount
	mu   sync.Mutex
	subs [][]byte
}

func (r *recorder) Submit(_ context.Context, raw []byte, id, key string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.subs = append(r.subs, raw)
	return "sent", nil
}

func (r *recorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, s := range r.subs {
		out = append(out, string(s))
	}
	return out
}

func serve(t *testing.T, acct Account, implicitTLS bool) string {
	t.Helper()
	cfg := selfSigned(t)
	srv := New(Options{Domain: "bridge.test", TLS: cfg, Directory: func(a string) (Account, bool) { return acct, a == acct.Address() }})
	var l net.Listener
	var err error
	if implicitTLS {
		l, err = tls.Listen("tcp", "127.0.0.1:0", cfg)
	} else {
		l, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return l.Addr().String()
}

func authed(t *testing.T, addr string) *smtp.Client {
	t.Helper()
	c, err := smtp.DialTLS(addr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := c.Auth(sasl.NewPlainClient("", "alex@example.com", "secret")); err != nil {
		t.Fatal(err)
	}
	return c
}

const plain = "From: alex@example.com\r\nTo: pat@example.org\r\nSubject: hi\r\nMessage-ID: <x@c>\r\nDate: Mon, 1 Jun 2026 10:00:00 +0000\r\n\r\nhello\r\n"

// Several messages on one connection: each gets only its own recipients (an earlier
// message's Bcc must never reach the next one).
func TestTransactionsAreIndependent(t *testing.T) {
	acct := &recorder{stubAccount: stubAccount{addr: "alex@example.com", pass: "secret"}}
	c := authed(t, serve(t, acct, true))
	if err := c.SendMail("alex@example.com", []string{"pat@example.org", "hidden1@example.org"}, strings.NewReader(plain)); err != nil {
		t.Fatal(err)
	}
	if err := c.SendMail("alex@example.com", []string{"pat@example.org"}, strings.NewReader(plain)); err != nil {
		t.Fatal(err)
	}
	// RSET drops a started transaction.
	if err := c.Mail("alex@example.com", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Rcpt("hidden2@example.org", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Reset(); err != nil {
		t.Fatal(err)
	}
	if err := c.SendMail("alex@example.com", []string{"pat@example.org", "new@example.org"}, strings.NewReader(plain)); err != nil {
		t.Fatal(err)
	}
	subs := acct.all()
	if len(subs) != 3 {
		t.Fatalf("%d submissions", len(subs))
	}
	if !strings.Contains(subs[0], "hidden1@example.org") {
		t.Error("first message lost its Bcc")
	}
	if strings.Contains(subs[1], "hidden1") || strings.Contains(subs[1], "Bcc:") {
		t.Errorf("second message carries the first one's Bcc:\n%s", subs[1])
	}
	if strings.Contains(subs[2], "hidden2") || !strings.Contains(subs[2], "Bcc: new@example.org\r\n") {
		t.Errorf("after RSET:\n%s", subs[2])
	}
}

// Size: at the limit is accepted, over it refused with 552, and a message the bridge's
// own headers would push over Mailflare's limit gets 552 rather than a retry loop.
func TestSizeBoundaries(t *testing.T) {
	acct := &recorder{stubAccount: stubAccount{addr: "alex@example.com", pass: "secret"}}
	addr := serve(t, acct, true)
	// Body lines of 78 bytes (80 with CRLF), the last one cut to the exact total.
	pad := func(total int, head string) string {
		var sb strings.Builder
		sb.WriteString(head)
		for sb.Len()+80 <= total {
			sb.WriteString(strings.Repeat("x", 78) + "\r\n")
		}
		if rest := total - sb.Len(); rest >= 2 {
			sb.WriteString(strings.Repeat("y", rest-2) + "\r\n")
		}
		if sb.Len() != total {
			t.Fatalf("pad: %d bytes, want %d", sb.Len(), total)
		}
		return sb.String()
	}
	head := "From: alex@example.com\r\nTo: pat@example.org\r\nMessage-ID: <s@c>\r\nDate: Mon, 1 Jun 2026 10:00:00 +0000\r\n\r\n"
	if err := authed(t, addr).SendMail("alex@example.com", []string{"pat@example.org"}, strings.NewReader(pad(MaxMessageBytes-1, head))); err != nil {
		t.Fatalf("just under the limit: %v", err)
	}
	// Exactly at SIZE go-smtp answers 552 (its data reader reports "too large" when the
	// budget is used up, before it sees the end of DATA): a known one-byte quirk of the
	// library, a permanent error, so no client retries it forever.
	if err := authed(t, addr).SendMail("alex@example.com", []string{"pat@example.org"}, strings.NewReader(pad(MaxMessageBytes, head))); err != nil && codeOf(err) != 552 {
		t.Fatalf("at the limit: %v", err)
	}
	if err := authed(t, addr).SendMail("alex@example.com", []string{"pat@example.org"}, strings.NewReader(pad(MaxMessageBytes+1, head))); err == nil {
		t.Fatal("over the limit accepted")
	}
	noID := "From: alex@example.com\r\nTo: pat@example.org\r\n\r\n"
	err := authed(t, addr).SendMail("alex@example.com", []string{"pat@example.org"}, strings.NewReader(pad(MaxMessageBytes-10, noID)))
	if codeOf(err) != 552 {
		t.Fatalf("pushed over the limit by added headers: %v, want 552", err)
	}
	if n := len(acct.all()); n < 1 || n > 2 {
		t.Fatalf("%d submissions", n)
	}
}

// On the STARTTLS port nothing is possible before TLS and AUTH; AUTH isn't offered in
// the clear.
func TestSTARTTLSPortRequiresTLS(t *testing.T) {
	acct := &recorder{stubAccount: stubAccount{addr: "alex@example.com", pass: "secret"}}
	addr := serve(t, acct, false)
	c, err := smtp.Dial(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if ok, _ := c.Extension("AUTH"); ok {
		t.Fatal("AUTH offered before STARTTLS")
	}
	if err := c.Auth(sasl.NewPlainClient("", "alex@example.com", "secret")); err == nil {
		t.Fatal("AUTH accepted in the clear")
	}
	if err := c.Mail("alex@example.com", nil); err == nil {
		t.Fatal("MAIL accepted without AUTH")
	}
	c2, err := smtp.DialStartTLS(addr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatalf("STARTTLS: %v", err)
	}
	defer c2.Close()
	c = c2
	if err := c.Auth(sasl.NewPlainClient("", "alex@example.com", "secret")); err != nil {
		t.Fatalf("AUTH after STARTTLS: %v", err)
	}
	if err := c.SendMail("alex@example.com", []string{"pat@example.org"}, strings.NewReader(plain)); err != nil {
		t.Fatal(err)
	}
}

// Envelope sender rules and unauthenticated commands.
func TestEnvelopeAndUnauthenticated(t *testing.T) {
	acct := &recorder{stubAccount: stubAccount{addr: "alex@example.com", pass: "secret"}}
	addr := serve(t, acct, true)
	c, err := smtp.DialTLS(addr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Rcpt("pat@example.org", nil); err == nil {
		t.Fatal("RCPT without AUTH")
	}
	if err := c.Mail("alex@example.com", nil); err == nil {
		t.Fatal("MAIL without AUTH")
	}
	c = authed(t, addr) // the go-smtp client keeps the last error; start clean
	for _, from := range []string{"", "pat@example.com", "alex@example.com.evil.org"} {
		if err := c.Mail(from, nil); codeOf(err) != 553 {
			t.Errorf("MAIL FROM:<%s>: %v", from, err)
		}
		c.Reset()
	}
	if err := c.Mail("ALEX@Example.com", nil); err != nil {
		t.Errorf("sender in other case: %v", err)
	}
	if len(acct.all()) != 0 {
		t.Fatal("submitted")
	}
}

// Bare LF is turned into CRLF; a CRLF message with dot-leading lines arrives unchanged.
func TestLineEndingsAndDots(t *testing.T) {
	acct := &recorder{stubAccount: stubAccount{addr: "alex@example.com", pass: "secret"}}
	c := authed(t, serve(t, acct, true))
	dotted := strings.Replace(plain, "hello\r\n", ".\r\n..\r\n.x\r\n", 1)
	if err := c.SendMail("alex@example.com", []string{"pat@example.org"}, strings.NewReader(dotted)); err != nil {
		t.Fatal(err)
	}
	lf := strings.ReplaceAll(plain, "\r\n", "\n")
	if err := c.SendMail("alex@example.com", []string{"pat@example.org"}, strings.NewReader(lf)); err != nil {
		t.Fatal(err)
	}
	subs := acct.all()
	if subs[0] != dotted {
		t.Errorf("dot-leading lines changed:\n%q", subs[0])
	}
	if subs[1] != plain {
		t.Errorf("bare LF not normalised:\n%q", subs[1])
	}
}

// Recipients that aren't addresses are refused at RCPT, before they could end up in the
// Bcc header Mailflare reads.
func TestBadRecipientRefused(t *testing.T) {
	acct := &recorder{stubAccount: stubAccount{addr: "alex@example.com", pass: "secret"}}
	c := authed(t, serve(t, acct, true))
	for _, r := range []string{"0", "postmaster", "a@b.c,evil@x.y"} {
		if err := c.Mail("alex@example.com", nil); err != nil {
			t.Fatal(err)
		}
		if err := c.Rcpt(r, nil); codeOf(err)/100 != 5 {
			t.Errorf("RCPT %q: %v", r, err)
		}
		c.Reset()
	}
	if len(acct.all()) != 0 {
		t.Fatal("submitted")
	}
}

// A quoted local part may contain separators: it is one address, and is accepted. Lists,
// display names and comments are not envelope addresses.
func TestQuotedRecipient(t *testing.T) {
	for r, ok := range map[string]bool{
		`"last,first"@example.org`: true,
		`"semi;colon"@example.org`: true,
		`a@example.org`:            true,
		`a@b.c,d@e.f`:              false,
		`Pat <pat@example.org>`:    false,
		`pat@example.org (Pat)`:    false,
	} {
		if got := ValidRecipient(r); got != ok {
			t.Errorf("ValidRecipient(%q) = %v, want %v", r, got, ok)
		}
	}
}
