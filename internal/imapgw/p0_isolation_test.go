package imapgw

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

// P0: one app password reaching two addresses serves them as two separate accounts.
// Nothing a client does in one (read, search, flag, move, delete, append, send, Sent
// bookkeeping) may read or change the other, even with the same folder names and the
// same Message-ID headers on both sides.

type isoEnv struct {
	b               *bridge
	f               *mailflaretest.Server
	alex, pat       *imapclient.Client
	alexID, patID   string // the same message (same bytes, same Message-ID) in each inbox
	alexOnly, patOk string
}

func newIsoEnv(t *testing.T) *isoEnv {
	t.Helper()
	f := mailflaretest.New("pw", "Alex <alex@example.com>", "Pat <pat@example.com>")
	t.Cleanup(f.Close)
	f.AddFolder("c-proj", "Projects", "1")
	f.AddFolder("p-proj", "Projects", "2")
	shared := []byte("From: boss@example.org\r\nTo: alex@example.com, pat@example.com\r\nSubject: team news\r\nMessage-ID: <shared@example.org>\r\nDate: Mon, 1 Jun 2026 10:00:00 +0000\r\n\r\nfor both\r\n")
	e := &isoEnv{f: f}
	e.alexID = f.Deliver("1-inbox", shared)
	e.patID = f.Deliver("2-inbox", shared)
	e.alexOnly = f.Deliver("1-inbox", []byte("From: a@example.org\r\nTo: alex@example.com\r\nSubject: alex secret\r\nMessage-ID: <c-only@example.org>\r\n\r\nzebra\r\n"))
	e.patOk = f.Deliver("2-inbox", []byte("From: a@example.org\r\nTo: pat@example.com\r\nSubject: pat secret\r\nMessage-ID: <p-only@example.org>\r\n\r\ngiraffe\r\n"))
	e.b = startBridge(t, f, t.TempDir(), "alex@example.com", "pat@example.com")
	// Both log in at the same time.
	var wg sync.WaitGroup
	for _, a := range []string{"alex@example.com", "pat@example.com"} {
		wg.Add(1)
		go func() { defer wg.Done(); e.b.login(a, "pw") }()
	}
	wg.Wait()
	e.alex = e.b.imap("alex@example.com", "pw")
	e.pat = e.b.imap("pat@example.com", "pw")
	return e
}

func TestIsolationRead(t *testing.T) {
	e := newIsoEnv(t)
	for _, tc := range []struct {
		cl            *imapclient.Client
		mine, theirs  string
		mineW, theirW string
	}{
		{e.alex, "<c-only@example.org>", "<p-only@example.org>", "zebra", "giraffe"},
		{e.pat, "<p-only@example.org>", "<c-only@example.org>", "giraffe", "zebra"},
	} {
		v := view(t, tc.cl, "INBOX", true)
		if len(v.uids) != 2 {
			t.Fatalf("inbox has %d messages", len(v.uids))
		}
		if _, ok := v.byMsgID["c-only@example.org"]; ok != (tc.mine == "<c-only@example.org>") {
			t.Fatal("wrong account's message visible")
		}
		for _, body := range v.bodies {
			if bytes.Contains(body, []byte(tc.theirW)) {
				t.Fatal("other account's body readable")
			}
		}
		// SEARCH cannot find the other account's mail, by text or header.
		if _, err := tc.cl.Select("INBOX", nil).Wait(); err != nil {
			t.Fatal(err)
		}
		for _, crit := range []*imap.SearchCriteria{
			{Body: []string{tc.theirW}},
			{Header: []imap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: strings.Trim(tc.theirs, "<>")}}},
		} {
			res, err := tc.cl.UIDSearch(crit, nil).Wait()
			if err != nil || len(res.AllUIDs()) != 0 {
				t.Fatalf("search found the other account's mail: %v %v", res, err)
			}
		}
		res, err := tc.cl.UIDSearch(&imap.SearchCriteria{Body: []string{tc.mineW}}, nil).Wait()
		if err != nil || len(res.AllUIDs()) != 1 {
			t.Fatalf("search for own mail: %v %v", res, err)
		}
		// The same-named folder is the account's own.
		if v := view(t, tc.cl, "Projects", false); len(v.uids) != 0 {
			t.Fatal("Projects not empty")
		}
	}
}

func TestIsolationWrites(t *testing.T) {
	e := newIsoEnv(t)
	uidOf := func(cl *imapclient.Client, msgID string) imap.UID {
		t.Helper()
		if _, err := cl.Select("INBOX", nil).Wait(); err != nil {
			t.Fatal(err)
		}
		res, err := cl.UIDSearch(&imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: msgID}}}, nil).Wait()
		if err != nil || len(res.AllUIDs()) != 1 {
			t.Fatalf("uid of %s: %v %v", msgID, res, err)
		}
		return res.AllUIDs()[0]
	}
	// STORE on the shared message in Alex's account: Pat's copy untouched.
	u := uidOf(e.alex, "shared@example.org")
	if err := e.alex.Store(imap.UIDSetNum(u), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagFlagged, imap.FlagSeen}}, nil).Close(); err != nil {
		t.Fatal(err)
	}
	if c, _ := e.f.Email(e.alexID); !c.Flagged || !c.Seen {
		t.Fatal("flag not written to Alex's email")
	}
	if p, _ := e.f.Email(e.patID); p.Flagged || p.Seen {
		t.Fatal("Alex's STORE changed Pat's email")
	}
	// MOVE into the same-named folder: Alex's own Projects.
	if _, err := e.alex.Move(imap.UIDSetNum(u), "Projects").Wait(); err != nil {
		t.Fatal(err)
	}
	if c, _ := e.f.Email(e.alexID); c.Mailbox != "c-proj" {
		t.Fatalf("moved into %s", c.Mailbox)
	}
	// EXPUNGE in Pat's account.
	pu := uidOf(e.pat, "shared@example.org")
	if err := e.pat.Store(imap.UIDSetNum(pu), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close(); err != nil {
		t.Fatal(err)
	}
	if err := e.pat.UIDExpunge(imap.UIDSetNum(pu)).Close(); err != nil {
		t.Fatal(err)
	}
	if p, _ := e.f.Email(e.patID); p.Mailbox != "2-trash" {
		t.Fatalf("Pat's email in %s", p.Mailbox)
	}
	if c, _ := e.f.Email(e.alexID); c.Mailbox != "c-proj" || !c.Flagged {
		t.Fatal("Pat's EXPUNGE touched Alex's email")
	}
	// APPEND to Drafts lands in the account's own Drafts.
	draft := []byte("From: alex@example.com\r\nTo: x@example.org\r\nSubject: d\r\nMessage-ID: <d@c>\r\n\r\nx\r\n")
	app := e.alex.Append("Drafts", int64(len(draft)), nil)
	app.Write(draft)
	app.Close()
	if _, err := app.Wait(); err != nil {
		t.Fatal(err)
	}
	if len(e.f.EmailIDs("1-drafts")) != 1 || len(e.f.EmailIDs("2-drafts")) != 0 {
		t.Fatal("draft in the wrong account")
	}
	// Polls of both accounts after all that: each sees only its own changes.
	e.b.poll("alex@example.com")
	e.b.poll("pat@example.com")
	if v := view(t, e.pat, "INBOX", false); len(v.uids) != 1 {
		t.Fatalf("Pat inbox %d", len(v.uids))
	}
	if v := view(t, e.pat, "Trash", false); len(v.uids) != 1 {
		t.Fatalf("Pat trash %d", len(v.uids))
	}
	if v := view(t, e.alex, "Projects", false); len(v.uids) != 1 {
		t.Fatalf("Alex projects %d", len(v.uids))
	}
	if v := view(t, e.alex, "Trash", false); len(v.uids) != 0 {
		t.Fatalf("Alex trash %d", len(v.uids))
	}
}

func TestIsolationSMTP(t *testing.T) {
	e := newIsoEnv(t)
	alex := e.b.smtp("alex@example.com", "pw")
	// Alex's session can't send as Pat, by envelope or header.
	if err := alex.Mail("pat@example.com", nil); codeOf(err) != 553 {
		t.Fatalf("MAIL FROM another account: %v", err)
	}
	alex.Reset()
	asPat := []byte("From: pat@example.com\r\nTo: far@example.org\r\nSubject: spoof\r\n\r\nx\r\n")
	if err := alex.SendMail("alex@example.com", []string{"far@example.org"}, bytes.NewReader(asPat)); codeOf(err) != 553 {
		t.Fatalf("From: another account: %v", err)
	}
	if len(e.f.Submissions()) != 0 {
		t.Fatal("spoofed message submitted")
	}
	// Both send a message with the same Message-ID; each APPEND matches only its own.
	same := func(from string) []byte {
		return fmt.Appendf(nil, "From: %s\r\nTo: far@example.org\r\nSubject: from %s\r\nMessage-ID: <dup@client>\r\nDate: Mon, 1 Jun 2026 10:00:00 +0000\r\n\r\nx\r\n", from, from)
	}
	pat := e.b.smtp("pat@example.com", "pw")
	if err := alex.SendMail("alex@example.com", []string{"far@example.org"}, bytes.NewReader(same("alex@example.com"))); err != nil {
		t.Fatal(err)
	}
	if err := pat.SendMail("pat@example.com", []string{"far@example.org"}, bytes.NewReader(same("pat@example.com"))); err != nil {
		t.Fatal(err)
	}
	subs := e.f.Submissions()
	if len(subs) != 2 || subs[0].From != "alex@example.com" || subs[1].From != "pat@example.com" {
		t.Fatalf("submissions %+v", subs)
	}
	appendSent := func(cl *imapclient.Client, raw []byte) error {
		a := cl.Append("Sent", int64(len(raw)), &imap.AppendOptions{Flags: []imap.Flag{imap.FlagSeen}})
		a.Write(raw)
		a.Close()
		_, err := a.Wait()
		return err
	}
	if err := appendSent(e.alex, same("alex@example.com")); err != nil {
		t.Fatalf("Alex's APPEND to Sent: %v", err)
	}
	// Alex appending a second copy (Pat's bytes, same Message-ID) finds nothing of
	// Pat's to match.
	if err := appendSent(e.alex, same("pat@example.com")); err == nil {
		t.Fatal("Alex's APPEND matched Pat's submission")
	}
	if err := appendSent(e.pat, same("pat@example.com")); err != nil {
		t.Fatalf("Pat's APPEND to Sent: %v", err)
	}
	e.b.poll("alex@example.com")
	e.b.poll("pat@example.com")
	cs, ps := view(t, e.alex, "Sent", true), view(t, e.pat, "Sent", true)
	if len(cs.uids) != 1 || len(ps.uids) != 1 {
		t.Fatalf("Sent: alex %d, pat %d", len(cs.uids), len(ps.uids))
	}
	if !bytes.Contains(cs.bodies["dup@client"], []byte("from alex")) || !bytes.Contains(ps.bodies["dup@client"], []byte("from pat")) {
		t.Fatal("Sent copies crossed accounts")
	}
}

// A password that reaches only one address can't log in as the other, by IMAP or SMTP.
func TestIsolationScopedPassword(t *testing.T) {
	e := newIsoEnv(t)
	e.f.AddPassword("alex-only", "1")
	cl, err := e.b.dialIMAP(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := cl.Login("pat@example.com", "alex-only").Wait(); err == nil {
		t.Fatal("IMAP login to Pat with Alex's password")
	}
	c, err := smtp.DialTLS(e.b.smtpAddr, insecureTLS())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Auth(sasl.NewPlainClient("", "pat@example.com", "alex-only")); err == nil {
		t.Fatal("SMTP login to Pat with Alex's password")
	}
	// And a new password for Alex works and still shows only Alex.
	cl2 := e.b.imap("alex@example.com", "alex-only")
	if v := view(t, cl2, "INBOX", false); len(v.uids) != 2 {
		t.Fatalf("inbox %d", len(v.uids))
	}
	if _, ok := view(t, cl2, "INBOX", false).byMsgID["p-only@example.org"]; ok {
		t.Fatal("Pat's mail visible")
	}
}

// A webhook naming one address syncs that account only.
func TestIsolationWebhook(t *testing.T) {
	e := newIsoEnv(t)
	e.f.Deliver("1-inbox", msg(1, "alex@example.com"))
	e.f.Deliver("2-inbox", msg(2, "pat@example.com"))
	pat := e.b.conn("pat@example.com")
	synced := pat.Synced()
	if n := e.b.srv.PollAccounts([]string{"Pat@Example.com"}); n != 1 {
		t.Fatalf("webhook asked %d accounts", n)
	}
	recv(t, "Pat's poll", synced)
	if v := view(t, e.pat, "INBOX", false); len(v.uids) != 3 {
		t.Fatalf("Pat inbox %d", len(v.uids))
	}
	if v := view(t, e.alex, "INBOX", false); len(v.uids) != 2 {
		t.Fatalf("Alex synced on Pat's webhook: %d", len(v.uids))
	}
}

// Removing one account leaves the other's sessions, data and sending untouched.
func TestIsolationRemoval(t *testing.T) {
	e := newIsoEnv(t)
	patSMTP := e.b.smtp("pat@example.com", "pw")
	if err := e.b.srv.SetAccounts(e.b.ctx, []string{"pat@example.com"}); err != nil {
		t.Fatal(err)
	}
	if v := view(t, e.pat, "INBOX", true); len(v.uids) != 2 {
		t.Fatalf("Pat's session after Alex's removal: %d", len(v.uids))
	}
	e.f.Deliver("2-inbox", msg(3, "pat@example.com"))
	e.b.poll("pat@example.com")
	if v := view(t, e.pat, "INBOX", false); len(v.uids) != 3 {
		t.Fatal("Pat's sync broken by Alex's removal")
	}
	raw := []byte("From: pat@example.com\r\nTo: far@example.org\r\nSubject: still here\r\n\r\nx\r\n")
	if err := patSMTP.SendMail("pat@example.com", []string{"far@example.org"}, bytes.NewReader(raw)); err != nil {
		t.Fatalf("Pat's SMTP after Alex's removal: %v", err)
	}
	if n := e.f.EmailCount(); n < 5 {
		t.Fatalf("Mailflare lost mail: %d", n)
	}
}
