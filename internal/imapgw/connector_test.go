package imapgw

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ProtonMail/gluon/imap"

	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

func newTestConnector(t *testing.T, f *mailflaretest.Server, addr string) *Connector {
	t.Helper()
	return New(addr, Options{MailflareURL: f.URL, HTTP: f.Client(), PollInterval: time.Hour, FirstSyncWait: time.Millisecond, StatePath: t.TempDir() + "/state.json"})
}

func TestAuthorize(t *testing.T) {
	ctx := context.Background()
	f := mailflaretest.New("abcd efgh", "Alex <alex@example.com>", "Other <other@example.com>")
	f.Password = "abcdefgh"
	defer f.Close()
	c := newTestConnector(t, f, "alex@example.com")

	if c.Authorize(ctx, "other@example.com", []byte("abcdefgh")) {
		t.Fatal("authorized another address")
	}
	if f.CallCount("Mailbox/get") != 0 {
		t.Fatal("another address caused a Mailflare call")
	}
	if c.Authorize(ctx, "alex@example.com", []byte("wrong")) {
		t.Fatal("authorized a wrong password")
	}
	signal := c.LoggedIn()
	if !c.Authorize(ctx, " Alex@Example.com", []byte("abcd efgh")) {
		t.Fatal("spaced password refused")
	}
	select {
	case <-signal:
	default:
		t.Fatal("LoggedIn not signalled")
	}
	calls := f.CallCount("Mailbox/get")
	if !c.Authorize(ctx, "alex@example.com", []byte("abcdefgh")) || f.CallCount("Mailbox/get") != calls {
		t.Fatal("verified password not cached")
	}
	if _, err := c.Store(); err != nil {
		t.Fatal(err)
	}
	c.Forget()
	if _, err := c.Store(); !errors.Is(err, ErrNotLoggedIn) {
		t.Fatalf("after Forget: %v", err)
	}
}

func TestAuthorizeFailureLimit(t *testing.T) {
	ctx := context.Background()
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	defer f.Close()
	c := newTestConnector(t, f, "alex@example.com")
	now := time.Now()
	c.now = func() time.Time { return now }

	for range maxFailures {
		c.Authorize(ctx, "alex@example.com", []byte("bad"))
	}
	calls := f.CallCount("Mailbox/get")
	if c.Authorize(ctx, "alex@example.com", []byte("pw")) {
		t.Fatal("authorized while locked out")
	}
	if f.CallCount("Mailbox/get") != calls {
		t.Fatal("locked-out login still reached Mailflare")
	}
	now = now.Add(failureWindow + time.Second)
	if !c.Authorize(ctx, "alex@example.com", []byte("pw")) {
		t.Fatal("still locked out after the window")
	}
}

func TestLiteralAndFlags(t *testing.T) {
	ctx := context.Background()
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	defer f.Close()
	id := f.Deliver("1-inbox", []byte("Subject: hi\r\n\r\nbody\r\n"))
	c := newTestConnector(t, f, "alex@example.com")

	if _, err := c.GetMessageLiteral(ctx, imap.MessageID(id)); !errors.Is(err, ErrNotLoggedIn) {
		t.Fatalf("before login: %v", err)
	}
	c.Authorize(ctx, "alex@example.com", []byte("pw"))
	raw, err := c.GetMessageLiteral(ctx, imap.MessageID(id))
	if err != nil || string(raw) != "Subject: hi\r\n\r\nbody\r\n" {
		t.Fatalf("literal %q %v", raw, err)
	}
	if err := c.MarkMessagesSeen(ctx, nil, []imap.MessageID{imap.MessageID(id)}, true); err != nil {
		t.Fatal(err)
	}
	if err := c.MarkMessagesFlagged(ctx, nil, []imap.MessageID{imap.MessageID(id)}, true); err != nil {
		t.Fatal(err)
	}
	if e, _ := f.Email(id); !e.Seen || !e.Flagged {
		t.Fatalf("flags not written: %+v", e)
	}

	f.Password = "rotated"
	if _, err := c.GetMessageLiteral(ctx, imap.MessageID(id)); err == nil {
		t.Fatal("no error after the password was revoked")
	}
	if _, err := c.Store(); !errors.Is(err, ErrNotLoggedIn) {
		t.Fatal("revoked password not forgotten")
	}
}
