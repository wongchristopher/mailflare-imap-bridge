package imapgw

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

// TestEndToEnd drives the real gluon server and connector over IMAP against the
// fake Mailflare: login, LIST, FETCH, \Seen/\Flagged write-through, remote changes
// pushed to IDLE, refused commands, restart keeping UIDs, and account removal.
func TestEndToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const addr, pass = "alex@example.com", "app-pass"
	f := mailflaretest.New(pass, "Alex <alex@example.com>")
	defer f.Close()
	f.AddFolder("u-arch", "Archive", "1")
	raw := func(i int) []byte {
		return fmt.Appendf(nil, "From: a@example.org\r\nTo: alex@example.com\r\nSubject: hello %d\r\nMessage-ID: <m%d@example.org>\r\nDate: Mon, 1 Jun 2026 10:00:00 +0000\r\n\r\nbody %d\r\n", i, i, i)
	}
	var ids []string
	for i := range 3 {
		ids = append(ids, f.Deliver("1-inbox", raw(i)))
	}
	f.SetFlags(ids[0], true, false)

	dataDir := t.TempDir()
	start := func() (*Server, string, func()) {
		srv, err := NewServer(ServerOptions{DataDir: dataDir, MailflareURL: f.URL, HTTP: f.Client(), PollInterval: time.Hour, Log: slog.Default()})
		if err != nil {
			t.Fatal(err)
		}
		if err := srv.SetAccounts(ctx, []string{addr}); err != nil {
			t.Fatal(err)
		}
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go srv.Serve(ctx, l)
		return srv, l.Addr().String(), func() {
			l.Close()
			srv.Close(context.Background())
		}
	}
	events := make(chan string, 100)
	dial := func(hostport string) *imapclient.Client {
		t.Helper()
		conn, err := net.Dial("tcp", hostport)
		if err != nil {
			t.Fatal(err)
		}
		return imapclient.New(conn, &imapclient.Options{UnilateralDataHandler: &imapclient.UnilateralDataHandler{
			Expunge: func(uint32) { events <- "expunge" },
			Mailbox: func(d *imapclient.UnilateralDataMailbox) {
				if d.NumMessages != nil {
					events <- fmt.Sprintf("exists %d", *d.NumMessages)
				}
			},
			Fetch: func(m *imapclient.FetchMessageData) {
				for m.Next() != nil {
				}
				events <- "fetch"
			},
		}})
	}
	waitEvent := func(want string) {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for {
			select {
			case e := <-events:
				if e == want {
					return
				}
			case <-deadline:
				t.Fatalf("no %q pushed within 10 s", want)
			}
		}
	}

	srv, hostport, stop := start()
	conn, _ := srv.Connector(addr)

	cl := dial(hostport)
	if err := cl.Login(addr, "wrong").Wait(); err == nil {
		t.Fatal("wrong password accepted")
	}
	cl.Close()
	cl = dial(hostport)
	synced := conn.Synced()
	if err := cl.Login(strings.ToUpper(addr), "app-pass").Wait(); err != nil {
		t.Fatalf("login: %v", err)
	}
	<-synced

	// LIST with SPECIAL-USE.
	list, err := cl.List("", "*", nil).Collect()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, m := range list {
		var attrs []string
		for _, a := range m.Attrs {
			switch a {
			case imap.MailboxAttrHasNoChildren, imap.MailboxAttrHasChildren, imap.MailboxAttrMarked, imap.MailboxAttrUnmarked:
			default:
				attrs = append(attrs, string(a))
			}
		}
		got[m.Mailbox] = strings.Join(attrs, ",")
	}
	for name, attr := range map[string]string{"INBOX": "", "Sent": `\Sent`, "Drafts": `\Drafts`, "Archive": `\Archive`, "Junk": `\Junk`, "Trash": `\Trash`, "u.Archive": ""} {
		if a, ok := got[name]; !ok || a != attr {
			t.Errorf("LIST %s: got %q (present %v), want %q", name, a, ok, attr)
		}
	}

	// SELECT + FETCH: bodies and flags.
	sel, err := cl.Select("INBOX", nil).Wait()
	if err != nil || sel.NumMessages != 3 {
		t.Fatalf("select: %v %+v", err, sel)
	}
	uidValidity := sel.UIDValidity
	full := &imap.FetchItemBodySection{Peek: true}
	msgs, err := cl.Fetch(imap.SeqSetNum(1, 2, 3), &imap.FetchOptions{UID: true, Flags: true, Envelope: true, BodySection: []*imap.FetchItemBodySection{full}}).Collect()
	if err != nil {
		t.Fatal(err)
	}
	uids := map[string]imap.UID{}
	for _, m := range msgs {
		uids[m.Envelope.MessageID] = m.UID
		i := int(m.Envelope.MessageID[1] - '0')
		body := m.FindBodySection(full)
		if !bytes.Contains(body, []byte(fmt.Sprintf("Subject: hello %d\r\n", i))) || !bytes.HasSuffix(body, fmt.Appendf(nil, "\r\n\r\nbody %d\r\n", i)) {
			t.Errorf("message %d body:\n%s", i, body)
		}
		if seen := slices.Contains(m.Flags, imap.FlagSeen); seen != (i == 0) {
			t.Errorf("message %d \\Seen = %v", i, seen)
		}
	}

	// \Flagged writes through to Mailflare.
	if err := cl.Store(imap.UIDSetNum(uids["m1@example.org"]), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagFlagged}}, nil).Close(); err != nil {
		t.Fatal(err)
	}
	if e, _ := f.Email(ids[1]); !e.Flagged {
		t.Fatal("\\Flagged not written to Mailflare")
	}
	// Refusals: COPY into Sent, and a MOVE Mailflare can't do (into Drafts). Nothing changes.
	if _, err := cl.Copy(imap.UIDSetNum(uids["m2@example.org"]), "Sent").Wait(); err == nil {
		t.Fatal("COPY into Sent accepted")
	}
	if _, err := cl.Move(imap.UIDSetNum(uids["m2@example.org"]), "Drafts").Wait(); err == nil {
		t.Fatal("MOVE into Drafts accepted")
	}
	if e, _ := f.Email(ids[2]); e.Mailbox != "1-inbox" {
		t.Fatal("refused command changed Mailflare")
	}

	// Remote changes reach an IDLE client.
	idle, err := cl.Idle()
	if err != nil {
		t.Fatal(err)
	}
	f.Deliver("1-inbox", raw(3))
	conn.PollNow()
	waitEvent("exists 4")
	f.SetFlags(ids[2], false, true)
	conn.PollNow()
	waitEvent("fetch")
	f.Move(ids[0], "1-archive")
	conn.PollNow()
	waitEvent("expunge")
	idle.Close()
	idle.Wait()
	cl.Logout().Wait()

	// Restart: same UIDVALIDITY and UIDs, no re-download.
	stop()
	downloads := f.Downloads
	srv, hostport, stop = start()
	defer stop()
	conn, _ = srv.Connector(addr)
	cl = dial(hostport)
	synced = conn.Synced()
	if err := cl.Login(addr, pass).Wait(); err != nil {
		t.Fatal(err)
	}
	<-synced
	sel, err = cl.Select("INBOX", nil).Wait()
	if err != nil {
		t.Fatal(err)
	}
	if sel.UIDValidity != uidValidity || sel.NumMessages != 3 {
		t.Fatalf("after restart: UIDVALIDITY %d (was %d), %d messages", sel.UIDValidity, uidValidity, sel.NumMessages)
	}
	msgs, err = cl.Fetch(imap.SeqSetNum(1, 2, 3), &imap.FetchOptions{UID: true, Envelope: true}).Collect()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if want, ok := uids[m.Envelope.MessageID]; ok && want != m.UID {
			t.Errorf("%s: UID %d after restart, was %d", m.Envelope.MessageID, m.UID, want)
		}
	}
	if f.Downloads != downloads {
		t.Errorf("restart downloaded %d messages again", f.Downloads-downloads)
	}
	cl.Logout().Wait()

	// Removing the account: login refused, local state gone.
	if err := srv.SetAccounts(ctx, nil); err != nil {
		t.Fatal(err)
	}
	cl = dial(hostport)
	if err := cl.Login(addr, pass).Wait(); err == nil {
		t.Fatal("login accepted after the account was removed")
	}
	cl.Close()
	if len(srv.registry.Addresses()) != 0 {
		t.Fatal("registry still lists the removed account")
	}
}
