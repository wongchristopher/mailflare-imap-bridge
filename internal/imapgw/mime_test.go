package imapgw

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

// MIME round trips: what a mail app submits reaches Mailflare unchanged (apart from the
// documented Bcc/Message-ID/Date additions), and what IMAP then shows in Sent is the
// app's own bytes, attachments intact.
//
// Mailflare limitation: it rebuilds the message it sends from parsed
// fields (no custom headers, new Message-ID, broken cid: references), so recipients
// don't get these bytes. The bridge can't change that; it guarantees the submission
// and the Sent copy.
//
// gluon limitation: gluon stores every message with one extra header line on top,
// "X-Pm-Gluon-Id: <uuid>", and IMAP clients see it in BODY[] and RFC822.SIZE. It is
// stable for the message's life and outside any signed MIME part; withoutGluonID
// removes exactly that line so everything else can be compared byte for byte.

func withoutGluonID(t *testing.T, b []byte) []byte {
	t.Helper()
	const h = "X-Pm-Gluon-Id: "
	if !bytes.HasPrefix(b, []byte(h)) {
		t.Errorf("no %sheader on top (gluon changed?)", h)
		return b
	}
	i := bytes.Index(b, []byte("\r\n"))
	return b[i+2:]
}

// envelopeOf returns the To and Cc addresses of a message, plus extra.
func envelopeOf(t *testing.T, raw []byte, extra ...string) []string {
	t.Helper()
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, h := range []string{"To", "Cc"} {
		list, err := m.Header.AddressList(h)
		if err != nil && err != mail.ErrHeaderNotPresent {
			t.Fatalf("%s: %v", h, err)
		}
		for _, a := range list {
			out = append(out, a.Address)
		}
	}
	return append(out, extra...)
}

// attachments decodes every named part (filename or name) and returns its SHA-256.
func attachments(t *testing.T, raw []byte) map[string][32]byte {
	t.Helper()
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][32]byte{}
	var walk func(h map[string][]string, body io.Reader)
	walk = func(h map[string][]string, body io.Reader) {
		get := func(k string) string {
			if v := h[k]; len(v) > 0 {
				return v[0]
			}
			return ""
		}
		mt, params, _ := mime.ParseMediaType(get("Content-Type"))
		if strings.HasPrefix(mt, "multipart/") {
			mr := multipart.NewReader(body, params["boundary"])
			for {
				p, err := mr.NextRawPart()
				if err != nil {
					return
				}
				walk(p.Header, p)
			}
		}
		_, dp, _ := mime.ParseMediaType(get("Content-Disposition"))
		name := dp["filename"]
		if name == "" {
			name = params["name"]
		}
		if name == "" {
			return
		}
		data, _ := io.ReadAll(body)
		if strings.EqualFold(get("Content-Transfer-Encoding"), "base64") {
			data, err = io.ReadAll(base64.NewDecoder(base64.StdEncoding, bytes.NewReader(data)))
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		out[name] = sha256.Sum256(data)
	}
	walk(m.Header, m.Body)
	return out
}

func appendTo(cl *imapclient.Client, mailbox string, raw []byte, flags ...imap.Flag) error {
	a := cl.Append(mailbox, int64(len(raw)), &imap.AppendOptions{Flags: flags})
	a.Write(raw)
	a.Close()
	_, err := a.Wait()
	return err
}

func TestMIMERoundTrip(t *testing.T) {
	b, f := submitEnv(t)
	cl := b.imap("alex@example.com", "pw")
	fixtures := mailflaretest.Fixtures("alex@example.com")
	c := b.conn("alex@example.com")
	now := time.Now()
	c.now = func() time.Time { return now }

	for i, fx := range fixtures {
		sm := b.smtp("alex@example.com", "pw")
		rcpts := envelopeOf(t, fx.Raw, "hidden@example.org")
		if err := sm.SendMail("alex@example.com", rcpts, bytes.NewReader(fx.Raw)); err != nil {
			t.Fatalf("%s: send: %v", fx.Name, err)
		}
		sub := f.Submissions()[i]
		// The submission is the client's bytes with only the Bcc for the envelope-only
		// recipient added on top.
		want := append([]byte("Bcc: hidden@example.org\r\n"), fx.Raw...)
		if !bytes.Equal(sub.Original, want) {
			t.Errorf("%s: submitted bytes changed:\n%q", fx.Name, firstDiff(sub.Original, want))
		}
		if !strings.HasPrefix(fx.Name, "u") {
			if !slices.Equal(sub.To, []string{"pat@example.org", "jane@example.org"}) || !slices.Equal(sub.Cc, []string{"team@example.org", "boss@example.org"}) || !slices.Equal(sub.Bcc, []string{"hidden@example.org"}) {
				t.Errorf("%s: recipients To %v Cc %v Bcc %v", fx.Name, sub.To, sub.Cc, sub.Bcc)
			}
		}
		// Bcc recipients never appear in To or Cc.
		if hm, _ := mail.ReadMessage(bytes.NewReader(sub.Original)); strings.Contains(hm.Header.Get("To")+hm.Header.Get("Cc"), "hidden") {
			t.Errorf("%s: Bcc recipient visible in To/Cc", fx.Name)
		}
		// Even messages go through the client's APPEND, odd ones through the hold.
		if i%2 == 0 {
			if err := appendTo(cl, "Sent", fx.Raw, imap.FlagSeen); err != nil {
				t.Fatalf("%s: APPEND to Sent: %v", fx.Name, err)
			}
		}
	}
	now = now.Add(sentHold + time.Second)
	b.poll("alex@example.com")
	b.poll("alex@example.com")
	sent := view(t, cl, "Sent", true)
	if len(sent.uids) != len(fixtures) || len(sent.dups) != 0 {
		t.Fatalf("Sent has %d messages (dups %v), want %d", len(sent.uids), sent.dups, len(fixtures))
	}
	for i, fx := range fixtures {
		got := withoutGluonID(t, sent.bodies[trimAngles(fx.MessageID)])
		want := fx.Raw
		if i%2 == 1 {
			want = f.Submissions()[i].Original // the hold path shows what was submitted
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s: Sent bytes differ: %q", fx.Name, firstDiff(got, want))
		}
		for name, sum := range fx.Binary {
			if attachments(t, got)[name] != sum {
				t.Errorf("%s: attachment %s corrupted in Sent", fx.Name, name)
			}
		}
		if fx.Name == "signed" && !bytes.Equal(mailflaretest.SignedPart(got), mailflaretest.SignedPart(fx.Raw)) {
			t.Error("signed part modified")
		}
	}
}

// Drafts are stored and shown byte for byte too.
func TestMIMEDraftsRoundTrip(t *testing.T) {
	b, f := submitEnv(t)
	cl := b.imap("alex@example.com", "pw")
	for _, fx := range mailflaretest.Fixtures("alex@example.com") {
		if err := appendTo(cl, "Drafts", fx.Raw, imap.FlagDraft); err != nil {
			t.Fatalf("%s: %v", fx.Name, err)
		}
	}
	b.poll("alex@example.com")
	v := view(t, cl, "Drafts", true)
	for _, fx := range mailflaretest.Fixtures("alex@example.com") {
		if got := withoutGluonID(t, v.bodies[trimAngles(fx.MessageID)]); !bytes.Equal(got, fx.Raw) {
			t.Errorf("%s: draft bytes differ: %q", fx.Name, firstDiff(got, fx.Raw))
		}
	}
	if n := len(f.EmailIDs("1-drafts")); n != len(v.uids) {
		t.Fatalf("Mailflare %d drafts, IMAP %d", n, len(v.uids))
	}
}

// Missing, malformed and duplicated Message-ID headers.
func TestMessageIDVariants(t *testing.T) {
	b, f := submitEnv(t)
	cl := b.imap("alex@example.com", "pw")
	c := b.conn("alex@example.com")
	now := time.Now()
	c.now = func() time.Time { return now }
	send := func(raw string) {
		t.Helper()
		sm := b.smtp("alex@example.com", "pw")
		if err := sm.SendMail("alex@example.com", []string{"far@example.org"}, strings.NewReader(raw)); err != nil {
			t.Fatal(err)
		}
	}
	none := "From: alex@example.com\r\nTo: far@example.org\r\nSubject: no id\r\nDate: Mon, 1 Jun 2026 10:00:00 +0000\r\n\r\nx\r\n"
	bad := "From: alex@example.com\r\nTo: far@example.org\r\nSubject: bad id\r\nMessage-ID: not-an-id\r\nDate: Mon, 1 Jun 2026 10:00:00 +0000\r\n\r\nx\r\n"
	twice := "From: alex@example.com\r\nTo: far@example.org\r\nSubject: two ids\r\nMessage-ID: <first@c>\r\nMessage-ID: <second@c>\r\nDate: Mon, 1 Jun 2026 10:00:00 +0000\r\n\r\nx\r\n"
	send(none)
	send(bad)
	send(twice)
	subs := f.Submissions()
	if m, _ := mail.ReadMessage(bytes.NewReader(subs[0].Original)); !strings.HasPrefix(m.Header.Get("Message-ID"), "<") || !strings.HasSuffix(m.Header.Get("Message-ID"), "@example.com>") {
		t.Fatalf("generated Message-ID: %q", m.Header.Get("Message-ID"))
	}
	// The client's copies: the one without a Message-ID can't be matched (refused, shown
	// after the hold instead); the others match their send.
	if err := appendTo(cl, "Sent", []byte(none), imap.FlagSeen); err == nil {
		t.Error("APPEND without a Message-ID matched a send")
	}
	if err := appendTo(cl, "Sent", []byte(bad), imap.FlagSeen); err != nil {
		t.Errorf("malformed Message-ID: %v", err)
	}
	if err := appendTo(cl, "Sent", []byte(twice), imap.FlagSeen); err != nil {
		t.Errorf("duplicate Message-ID headers: %v", err)
	}
	now = now.Add(sentHold + time.Second)
	b.poll("alex@example.com")
	b.poll("alex@example.com")
	if s := view(t, cl, "Sent", false); len(s.uids) != 3 {
		t.Fatalf("Sent has %d messages, want 3", len(s.uids))
	}
}

func firstDiff(a, b []byte) string {
	n := min(len(a), len(b))
	for i := range n {
		if a[i] != b[i] {
			lo := max(0, i-40)
			return string(a[lo:min(len(a), i+40)]) + " <> " + string(b[lo:min(len(b), i+40)])
		}
	}
	if len(a) != len(b) {
		return "length " + itoa(len(a)) + " vs " + itoa(len(b))
	}
	return ""
}
