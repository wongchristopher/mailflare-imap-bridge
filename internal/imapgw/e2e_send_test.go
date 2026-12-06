package imapgw

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"mailflare-imap-bridge/internal/smtpgw"
)

func testTLS(t *testing.T) *tls.Config {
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

func (e *writeEnv) smtpClient() *smtp.Client {
	e.t.Helper()
	cfg := testTLS(e.t)
	srv := smtpgw.New(smtpgw.Options{Domain: "bridge.test", TLS: cfg, Directory: func(a string) (smtpgw.Account, bool) {
		if a == e.conn.Address() {
			return e.conn, true
		}
		return nil, false
	}})
	l, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	go srv.Serve(l)
	e.t.Cleanup(func() { srv.Close() })
	c, err := smtp.DialTLS(l.Addr().String(), &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { c.Close() })
	return c
}

func (e *writeEnv) fetchSent() (bodies [][]byte) {
	e.t.Helper()
	sel, err := e.cl.Select("Sent", nil).Wait()
	if err != nil {
		e.t.Fatal(err)
	}
	if sel.NumMessages == 0 {
		return nil
	}
	sec := &imap.FetchItemBodySection{Peek: true}
	msgs, err := e.cl.Fetch(imap.SeqSetNum(1, uint32(sel.NumMessages)), &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{sec}}).Collect()
	if err != nil {
		e.t.Fatal(err)
	}
	for _, m := range msgs {
		bodies = append(bodies, m.FindBodySection(sec))
	}
	return bodies
}

// TestSendEndToEnd sends over SMTP and checks what an IMAP client sees in Sent:
// the client's own bytes (attachment intact), exactly once, with or without its APPEND.
func TestSendEndToEnd(t *testing.T) {
	e := newWriteEnv(t)
	now := time.Now()
	e.conn.now = func() time.Time { return now }
	c := e.smtpClient()

	if err := c.Auth(sasl.NewPlainClient("", "alex@example.com", "wrong")); err == nil {
		t.Fatal("wrong password accepted")
	}
	if err := c.Auth(sasl.NewPlainClient("", "alex@example.com", "pw")); err != nil {
		t.Fatal(err)
	}
	// A header From that isn't the account is refused, nothing reaches Mailflare.
	err := c.SendMail("alex@example.com", []string{"far@example.org"}, strings.NewReader("From: boss@example.com\r\nTo: far@example.org\r\n\r\nx\r\n"))
	var se *smtp.SMTPError
	if !errors.As(err, &se) || se.Code != 553 || len(e.f.Submissions()) != 0 {
		t.Fatalf("wrong From: %v", err)
	}

	// 1. Send, then the client APPENDs its copy to Sent.
	m1 := clientMessage(1, true)
	if err := c.SendMail("alex@example.com", []string{"far@example.org", "hidden@example.org"}, bytes.NewReader(m1)); err != nil {
		t.Fatal(err)
	}
	subs := e.f.Submissions()
	if len(subs) != 1 || len(subs[0].Bcc) != 1 || subs[0].Bcc[0] != "hidden@example.org" {
		t.Fatalf("submissions %+v", subs)
	}
	e.poll()
	if got := e.fetchSent(); len(got) != 0 {
		t.Fatalf("Sent shows Mailflare's rebuild before the APPEND: %d messages", len(got))
	}
	app := e.cl.Append("Sent", int64(len(m1)), &imap.AppendOptions{Flags: []imap.Flag{imap.FlagSeen}})
	app.Write(m1)
	app.Close()
	if _, err := app.Wait(); err != nil {
		t.Fatalf("APPEND to Sent: %v", err)
	}
	e.poll()
	got := e.fetchSent()
	if len(got) != 1 || !bytes.Contains(got[0], []byte("PDFDATA")) || !bytes.Contains(got[0], []byte("Message-ID: <c1@client>")) {
		t.Fatalf("Sent after APPEND: %d messages", len(got))
	}

	// 2. Send, no APPEND: after the hold the client's bytes appear, once.
	m2 := clientMessage(2, true)
	if err := c.SendMail("alex@example.com", []string{"far@example.org"}, bytes.NewReader(m2)); err != nil {
		t.Fatal(err)
	}
	e.poll()
	if got := e.fetchSent(); len(got) != 1 {
		t.Fatalf("before the hold: %d messages in Sent", len(got))
	}
	now = now.Add(sentHold + time.Second)
	e.poll()
	e.poll()
	got = e.fetchSent()
	has := func(id string) (n int) {
		for _, b := range got {
			if bytes.Contains(b, []byte("Message-ID: "+id+"\r\n")) && bytes.Contains(b, []byte("PDFDATA")) {
				n++
			}
		}
		return
	}
	if len(got) != 2 || has("<c1@client>") != 1 || has("<c2@client>") != 1 { // order isn't fixed
		t.Fatalf("after the hold: %d messages\n%q", len(got), got)
	}

	// 3. A stray APPEND to Sent (no matching send) is refused, never silently dropped.
	stray := clientMessage(7, false)
	app = e.cl.Append("Sent", int64(len(stray)), nil)
	app.Write(stray)
	app.Close()
	if _, err := app.Wait(); err == nil {
		t.Fatal("stray APPEND to Sent accepted")
	}
}
