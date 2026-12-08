package imapgw

import (
	"bytes"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

// P0: Mailflare deletes every app password when the account password or 2FA changes
// (the usual reaction to a lost or stolen device). Once the bridge notices, sessions
// that logged in with the old password must lose access, cached mail included; nothing
// keeps using the old password; a new password restores everything. A Mailflare outage
// is not a revocation.

type revEnv struct {
	b    *bridge
	f    *mailflaretest.Server
	conn *Connector
}

func newRevEnv(t *testing.T) *revEnv {
	t.Helper()
	fastBackoff(t)
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	t.Cleanup(f.Close)
	for i := range 3 {
		f.Deliver("1-inbox", msg(i, "alex@example.com"))
	}
	b := startBridge(t, f, t.TempDir(), "alex@example.com")
	b.login("alex@example.com", "pw")
	return &revEnv{b: b, f: f, conn: b.conn("alex@example.com")}
}

// detect makes the bridge talk to Mailflare and waits until it has dropped the password.
func (e *revEnv) detect(t *testing.T) {
	t.Helper()
	e.conn.PollNow()
	waitFor(t, "the revocation to be noticed", func() bool { _, err := e.conn.Store(); return err != nil })
}

func TestRevocationEndsSessions(t *testing.T) {
	e := newRevEnv(t)
	cl := e.b.imap("alex@example.com", "pw")
	if v := view(t, cl, "INBOX", true); len(v.uids) != 3 {
		t.Fatalf("before: %d", len(v.uids))
	}
	if _, err := cl.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	sm := e.b.smtp("alex@example.com", "pw")

	e.f.RevokeAll()
	e.f.SetPassword("new")
	e.detect(t)

	// The open IMAP session can no longer read the cached messages.
	sec := &imap.FetchItemBodySection{Peek: true}
	msgs, err := cl.Fetch(imap.SeqSetNum(1, 2, 3), &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{sec}}).Collect()
	if err == nil {
		for _, m := range msgs {
			if bytes.Contains(m.FindBodySection(sec), []byte("body")) {
				t.Fatal("a session using the revoked password still reads cached mail")
			}
		}
	}
	// The open SMTP session can no longer send, and says to log in again.
	raw := []byte("From: alex@example.com\r\nTo: far@example.org\r\nSubject: x\r\n\r\nx\r\n")
	err = sm.SendMail("alex@example.com", []string{"far@example.org"}, bytes.NewReader(raw))
	if err == nil || len(e.f.Submissions()) != 0 {
		t.Fatalf("send after revocation: %v", err)
	}
	if c := codeOf(err); c != 454 && c != 535 && c != 0 {
		t.Errorf("send after revocation answered %d, want 454 (log in again)", c)
	}
	// New logins with the old password are refused; the new one works and syncs.
	cl2, _ := e.b.dialIMAP(nil)
	if err := cl2.Login("alex@example.com", "pw").Wait(); err == nil {
		t.Fatal("old password accepted after revocation")
	}
	e.f.Deliver("1-inbox", msg(9, "alex@example.com"))
	synced := e.conn.Synced()
	cl3 := e.b.imap("alex@example.com", "new")
	recv(t, "sync with the new password", synced)
	if v := view(t, cl3, "INBOX", true); len(v.uids) != 4 {
		t.Fatalf("after re-login: %d", len(v.uids))
	}
	sm2 := e.b.smtp("alex@example.com", "new")
	if err := sm2.SendMail("alex@example.com", []string{"far@example.org"}, bytes.NewReader(raw)); err != nil {
		t.Fatalf("send with the new password: %v", err)
	}
}

// After the bridge noticed, no background work uses the old password again.
func TestRevocationStopsBackgroundUse(t *testing.T) {
	e := newRevEnv(t)
	var rejected int
	e.f.RevokeAll()
	e.detect(t)
	inj := e.f.Inject(mailflaretest.Fault{Times: -1}) // counts every request from now on
	for range 5 {
		e.conn.PollNow()
		e.b.srv.PollAccounts(nil)
	}
	// Absence can't be awaited; give the engine a moment to (wrongly) act on the polls.
	time.Sleep(200 * time.Millisecond)
	rejected = inj.Struck()
	if rejected != 0 {
		t.Fatalf("%d requests to Mailflare after the password was dropped", rejected)
	}
}

// 5xx and network failures are outages: the password is kept and sessions go on.
func TestOutageIsNotRevocation(t *testing.T) {
	e := newRevEnv(t)
	cl := e.b.imap("alex@example.com", "pw")
	for _, f := range []mailflaretest.Fault{
		{Status: 503, Times: 5},
		{Status: 500, Times: 5},
		{Status: 403, Times: 5},
		{Drop: true, Times: 5},
	} {
		inj := e.f.Inject(f)
		e.conn.PollNow()
		waitFor(t, "the outage to be hit", func() bool { return inj.Struck() >= 2 })
		if _, err := e.conn.Store(); err != nil {
			t.Fatalf("%+v: password dropped on an outage", f)
		}
		e.f.ClearFaults()
	}
	e.b.poll("alex@example.com")
	if v := view(t, cl, "INBOX", true); len(v.uids) != 3 {
		t.Fatalf("session after outages: %d", len(v.uids))
	}
}

// A first login waits for the first sync. If Mailflare rejects the password during that
// sync, the waiting login is not yet a session the bridge can end: it must fail instead
// of going through with the revoked password.
func TestRevokedDuringFirstLogin(t *testing.T) {
	fastBackoff(t)
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	t.Cleanup(f.Close)
	f.Deliver("1-inbox", msg(0, "alex@example.com"))
	b := startBridge(t, f, t.TempDir(), "alex@example.com")
	conn := b.conn("alex@example.com")
	conn.opts.FirstSyncWait = 2 * time.Second
	g := mailflaretest.NewGate()
	f.Inject(mailflaretest.Fault{Op: "Email/query", Gate: g, Status: 401})

	done := make(chan error, 1)
	go func() {
		cl, err := b.dialIMAP(nil)
		if err != nil {
			done <- err
			return
		}
		if err := cl.Login("alex@example.com", "pw").Wait(); err != nil {
			done <- err
			return
		}
		// Logged in: can it read anything?
		_, err = cl.Select("INBOX", nil).Wait()
		done <- err
	}()
	<-g.Reached() // the login was verified; the first sync is listing the inbox
	f.RevokeAll()
	f.SetPassword("new")
	g.Release() // ... and Mailflare answers 401
	if err := recv(t, "the first login", done); err == nil {
		t.Fatal("a login went through with the password Mailflare rejected during its first sync")
	}
	if _, err := conn.Store(); err == nil {
		t.Fatal("password kept after revocation")
	}
	// The new password works.
	cl := b.imap("alex@example.com", "new")
	b.poll("alex@example.com")
	if v := view(t, cl, "INBOX", false); len(v.uids) != 1 {
		t.Fatalf("after re-login: %d", len(v.uids))
	}
}

// The narrow race for an account already synced: a session authorized just before the
// password was dropped, whose login event reached the session tracker only after the
// sessions were ended. Its login event is checked against the account's password.
func TestLateLoginEventAfterRevocation(t *testing.T) {
	e := newRevEnv(t)
	cl := e.b.imap("alex@example.com", "pw")
	var uid string
	var sid int
	waitFor(t, "the login event", func() bool {
		e.b.srv.sessMu.Lock()
		defer e.b.srv.sessMu.Unlock()
		for u, ids := range e.b.srv.sessions {
			for id := range ids {
				uid, sid = u, id
				return true
			}
		}
		return false
	})
	// The password is dropped, and dropSessions has (in this interleaving) already run
	// without seeing the session: replay its login event as it would arrive late.
	e.conn.Forget()
	e.b.srv.checkLogin(uid, sid)
	if _, err := cl.Select("INBOX", nil).Wait(); err == nil {
		t.Fatal("the late session still works after the password was dropped")
	}
	// A session logged in with a valid password survives the same check.
	e.f.SetPassword("new")
	cl2 := e.b.imap("alex@example.com", "new")
	e.b.srv.sessMu.Lock()
	var ids []int
	for id := range e.b.srv.sessions[uid] {
		ids = append(ids, id)
	}
	e.b.srv.sessMu.Unlock()
	for _, id := range ids {
		e.b.srv.checkLogin(uid, id)
	}
	if _, err := cl2.Select("INBOX", nil).Wait(); err != nil {
		t.Fatalf("valid session ended: %v", err)
	}
}
