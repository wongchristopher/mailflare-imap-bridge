package imapgw

import (
	"bytes"
	"fmt"
	"os"
	"runtime"
	"slices"
	"sync"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

// P1: concurrency between mail apps, the sync engine and Mailflare.

// stalePoll starts a poll whose Email/get answer is computed now but held until the
// returned release is called: the poll then applies what Mailflare said before
// whatever the test does in between.
func stalePoll(t *testing.T, e *partialEnv) (release func()) {
	t.Helper()
	gate := mailflaretest.NewGate()
	e.f.Inject(mailflaretest.Fault{Op: "Email/get", Phase: mailflaretest.AfterCommit, Gate: gate})
	c := e.b.conn("alex@example.com")
	synced := c.Synced()
	c.PollNow()
	recv(t, "the poll's Email/get", gate.Reached())
	return func() {
		t.Helper()
		gate.Release()
		recv(t, "the stale poll", synced)
	}
}

// A poll that read Mailflare before the client's MOVE must not move the message back.
func TestStalePollAfterMove(t *testing.T) {
	e := newPartialEnv(t, 3)
	e.f.SetFlags(e.ids[0], true, false) // m0 is in the next poll's changes
	release := stalePoll(t, e)
	if _, err := e.cl.Move(e.uids(t, 0), "Archive").Wait(); err != nil {
		t.Fatal(err)
	}
	release()
	if _, ok := view(t, e.cl, "INBOX", false).byMsgID[msgIDN(0)]; ok {
		t.Fatal("the stale poll moved the message back into INBOX")
	}
	e.b.poll("alex@example.com")
	matchesUpstream(t, e.f, e.cl, "1")
}

// ... nor bring back a message the client just deleted.
func TestStalePollAfterExpunge(t *testing.T) {
	e := newPartialEnv(t, 3)
	e.f.SetFlags(e.ids[1], false, true)
	release := stalePoll(t, e)
	set := e.uids(t, 1)
	e.cl.Store(set, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close()
	if err := e.cl.UIDExpunge(set).Close(); err != nil {
		t.Fatal(err)
	}
	release()
	if _, ok := view(t, e.cl, "INBOX", false).byMsgID[msgIDN(1)]; ok {
		t.Fatal("the stale poll brought the deleted message back into INBOX")
	}
	e.b.poll("alex@example.com")
	matchesUpstream(t, e.f, e.cl, "1")
	if _, ok := view(t, e.cl, "Trash", false).byMsgID[msgIDN(1)]; !ok {
		t.Fatal("deleted message not shown in Trash")
	}
}

// ... nor undo the client's flag.
func TestStalePollAfterStore(t *testing.T) {
	e := newPartialEnv(t, 3)
	e.f.SetFlags(e.ids[2], true, false)
	release := stalePoll(t, e)
	if err := e.cl.Store(e.uids(t, 2), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagFlagged}}, nil).Close(); err != nil {
		t.Fatal(err)
	}
	release()
	if !slices.Contains(view(t, e.cl, "INBOX", false).flags[msgIDN(2)], imap.FlagFlagged) {
		t.Fatal("the stale poll removed the client's \\Flagged")
	}
	if up, _ := e.f.Email(e.ids[2]); !up.Flagged || !up.Seen {
		t.Fatalf("Mailflare: %+v", up)
	}
}

// Two clients change different flags of the same messages at once: both changes stay.
func TestConcurrentFlagUpdates(t *testing.T) {
	e := newPartialEnv(t, 10)
	other := e.b.imap("alex@example.com", "pw")
	if _, err := other.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	var all imap.UIDSet
	all.AddRange(1, 0)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		errs <- e.cl.Store(all, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagSeen}}, nil).Close()
	}()
	go func() {
		defer wg.Done()
		errs <- other.Store(all, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagFlagged}}, nil).Close()
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	e.b.poll("alex@example.com")
	v := view(t, e.cl, "INBOX", false)
	for i, id := range e.ids {
		up, _ := e.f.Email(id)
		fl := v.flags[msgIDN(i)]
		if !up.Seen || !up.Flagged || !slices.Contains(fl, imap.FlagSeen) || !slices.Contains(fl, imap.FlagFlagged) {
			t.Fatalf("m%d: Mailflare seen=%v flagged=%v, client %v", i, up.Seen, up.Flagged, fl)
		}
	}
}

// A poll running while the client saves a draft must not show it twice.
func TestPollDuringDraftSave(t *testing.T) {
	e := newPartialEnv(t, 1)
	gate := mailflaretest.NewGate()
	e.f.Inject(mailflaretest.Fault{Op: "Email/import", Phase: mailflaretest.AfterCommit, Gate: gate})
	draft := []byte("From: alex@example.com\r\nTo: a@example.org\r\nSubject: draft\r\nMessage-ID: <draft1@c>\r\n\r\nv1\r\n")
	done := make(chan error, 1)
	app := e.b.imap("alex@example.com", "pw")
	go func() {
		a := app.Append("Drafts", int64(len(draft)), &imap.AppendOptions{Flags: []imap.Flag{imap.FlagSeen, imap.FlagDraft}})
		a.Write(draft)
		a.Close()
		_, err := a.Wait()
		done <- err
	}()
	recv(t, "the import", gate.Reached()) // the draft exists in Mailflare, the APPEND isn't done
	// A poll sees the new draft and downloads it. (gluon holds the account while the
	// APPEND runs, so the poll can only finish after it.)
	c := e.b.conn("alex@example.com")
	synced := c.Synced()
	downloads := e.f.DownloadCount()
	c.PollNow()
	waitFor(t, "the poll to fetch the draft", func() bool { return e.f.DownloadCount() > downloads })
	gate.Release()
	if err := recv(t, "APPEND", done); err != nil {
		t.Fatal(err)
	}
	recv(t, "the poll", synced)
	e.b.poll("alex@example.com")
	if v := view(t, e.cl, "Drafts", false); len(v.uids) != 1 || len(v.dups) != 0 {
		t.Fatalf("Drafts shows %d messages (dups %v); Mailflare has %d", len(v.uids), v.dups, len(e.f.EmailIDs("1-drafts")))
	}
	// Editing: v2 appended, v1 deleted, with polls in between.
	v2 := bytes.Replace(draft, []byte("v1"), []byte("v2"), 1)
	v2 = bytes.Replace(v2, []byte("draft1@c"), []byte("draft2@c"), 1)
	a := e.cl.Append("Drafts", int64(len(v2)), nil)
	a.Write(v2)
	a.Close()
	if _, err := a.Wait(); err != nil {
		t.Fatal(err)
	}
	e.b.poll("alex@example.com")
	dv := view(t, e.cl, "Drafts", false)
	if _, err := e.cl.Select("Drafts", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	old := imap.UIDSetNum(dv.byMsgID["draft1@c"])
	e.cl.Store(old, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close()
	if err := e.cl.UIDExpunge(old).Close(); err != nil {
		t.Fatal(err)
	}
	e.b.poll("alex@example.com")
	matchesUpstream(t, e.f, e.cl, "1")
	if n := len(e.f.EmailIDs("1-drafts")); n != 1 {
		t.Fatalf("Mailflare has %d drafts", n)
	}
}

// A poll running while a send is in flight must not show Mailflare's rebuilt copy in
// Sent before the bridge knows it belongs to that send.
func TestPollDuringSubmit(t *testing.T) {
	e := newPartialEnv(t, 1)
	gate := mailflaretest.NewGate()
	e.f.Inject(mailflaretest.Fault{Op: "EmailSubmission/set", Phase: mailflaretest.AfterCommit, Gate: gate})
	raw := clientMessage(1, true)
	done := make(chan error, 1)
	sm := e.b.smtp("alex@example.com", "pw")
	go func() { done <- sm.SendMail("alex@example.com", []string{"far@example.org"}, bytes.NewReader(raw)) }()
	recv(t, "the submission", gate.Reached())
	e.b.poll("alex@example.com") // Mailflare's rebuild is already in Sent
	gate.Release()
	if err := recv(t, "send", done); err != nil {
		t.Fatal(err)
	}
	a := e.cl.Append("Sent", int64(len(raw)), &imap.AppendOptions{Flags: []imap.Flag{imap.FlagSeen}})
	a.Write(raw)
	a.Close()
	appendErr := func() error { _, err := a.Wait(); return err }()
	e.b.poll("alex@example.com")
	s := view(t, e.cl, "Sent", true)
	if len(s.uids) != 1 {
		t.Fatalf("Sent shows %d messages (APPEND: %v)", len(s.uids), appendErr)
	}
	for _, body := range s.bodies {
		if !bytes.Contains(body, []byte("PDFDATA")) {
			t.Fatalf("Sent shows Mailflare's rebuild without the attachment (APPEND: %v)", appendErr)
		}
	}
}

// Many first logins at once (IMAP and SMTP): one sync, one copy of everything.
func TestConcurrentFirstLogins(t *testing.T) {
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	t.Cleanup(f.Close)
	for i := range 120 {
		f.Deliver("1-inbox", msg(i, "alex@example.com"))
	}
	b := startBridge(t, f, t.TempDir(), "alex@example.com")
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for range 6 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			cl, err := b.dialIMAP(nil)
			if err == nil {
				err = cl.Login("alex@example.com", "pw").Wait()
			}
			errs <- err
		}()
		go func() {
			defer wg.Done()
			c, err := smtp.DialTLS(b.smtpAddr, insecureTLS())
			if err == nil {
				defer c.Close()
				err = c.Auth(sasl.NewPlainClient("", "alex@example.com", "pw"))
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	b.poll("alex@example.com")
	cl := b.imap("alex@example.com", "pw")
	v := view(t, cl, "INBOX", false)
	if len(v.uids) != 120 || len(v.dups) != 0 {
		t.Fatalf("%d messages, dups %v", len(v.uids), v.dups)
	}
	if n := f.DownloadCount(); n != 120 {
		t.Fatalf("%d downloads for 120 messages: more than one sync ran", n)
	}
}

// A burst of webhooks (and polls) is coalesced: a bounded number of polls, nothing lost,
// no pile-up of goroutines.
func TestWebhookBurstCoalesced(t *testing.T) {
	e := newPartialEnv(t, 2)
	before := runtime.NumGoroutine()
	changes := e.f.CallCount("Email/changes")
	gate := mailflaretest.NewGate()
	e.f.Inject(mailflaretest.Fault{Op: "Email/changes", Gate: gate})
	c := e.b.conn("alex@example.com")
	c.PollNow()
	recv(t, "a poll in flight", gate.Reached())
	for i := range 500 {
		e.f.Deliver("1-inbox", msg(100+i, "alex@example.com"))
		e.b.srv.PollAccounts([]string{"alex@example.com"})
	}
	if g := runtime.NumGoroutine(); g > before+20 {
		t.Fatalf("%d goroutines after the burst (was %d)", g, before)
	}
	synced := c.Synced()
	gate.Release()
	recv(t, "the burst's polls", synced)
	e.b.poll("alex@example.com")
	if n := e.f.CallCount("Email/changes") - changes; n > 5 {
		t.Fatalf("%d polls for one burst", n)
	}
	if v := view(t, e.cl, "INBOX", false); len(v.uids) != 502 || len(v.dups) != 0 {
		t.Fatalf("after the burst: %d messages, dups %v", len(v.uids), v.dups)
	}
}

// Remote moves, deletions and flag changes while the first sync is running.
func TestRemoteChangesDuringInitialSync(t *testing.T) {
	fastBackoff(t)
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	t.Cleanup(f.Close)
	var ids []string
	for i := range 150 {
		ids = append(ids, f.Deliver("1-inbox", msg(i, "alex@example.com")))
	}
	b := startBridge(t, f, t.TempDir(), "alex@example.com")
	gate := mailflaretest.NewGate()
	f.Inject(mailflaretest.Fault{Op: "download", Nth: 60, Gate: gate})
	c := b.conn("alex@example.com")
	synced := c.Synced()
	startSync(b, "alex@example.com", "pw")
	recv(t, "downloads", gate.Reached())
	f.Move(ids[149], "1-archive") // already created (newest first)
	f.Move(ids[10], "1-archive")  // not created yet
	f.Destroy(ids[148])
	f.Destroy(ids[5])
	f.SetFlags(ids[147], true, true)
	f.SetFlags(ids[6], true, false)
	newID := f.Deliver("1-inbox", msg(999, "alex@example.com"))
	gate.Release()
	recv(t, "first sync", synced)
	b.poll("alex@example.com")
	cl := b.imap("alex@example.com", "pw")
	matchesUpstream(t, f, cl, "1")
	v := view(t, cl, "INBOX", false)
	if fl := v.flags[msgIDN(147)]; !slices.Contains(fl, imap.FlagFlagged) {
		t.Fatalf("m147 flags %v", fl)
	}
	if _, ok := v.byMsgID["m999@example.org"]; !ok {
		t.Fatalf("new mail %s missing", newID)
	}
}

// A long outage: the client keeps its view, the sync retries with growing waits and
// catches up afterwards.
func TestExtendedOutageRecovery(t *testing.T) {
	e := newPartialEnv(t, 5)
	before := view(t, e.cl, "INBOX", false)
	inj := e.f.Inject(mailflaretest.Fault{Status: 503, Times: 25})
	c := e.b.conn("alex@example.com")
	synced := c.Synced()
	c.PollNow()
	waitFor(t, "the outage to be retried", func() bool { return inj.Struck() >= 10 })
	if v := view(t, e.cl, "INBOX", true); len(v.uids) != 5 || v.uidValidity != before.uidValidity {
		t.Fatalf("view during the outage: %d", len(v.uids))
	}
	e.f.Deliver("1-inbox", msg(50, "alex@example.com"))
	recv(t, "recovery", synced)
	e.b.poll("alex@example.com")
	if inj.Struck() != 25 {
		t.Fatalf("struck %d", inj.Struck())
	}
	matchesUpstream(t, e.f, e.cl, "1")
	after := view(t, e.cl, "INBOX", false)
	for id, u := range before.byMsgID {
		if after.byMsgID[id] != u {
			t.Fatalf("%s changed UID after the outage", id)
		}
	}
}

// 429 during the first sync and during polls: waited out, progress kept, no repeats.
func TestRateLimitedSync(t *testing.T) {
	fastBackoff(t)
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	t.Cleanup(f.Close)
	for i := range 120 {
		f.Deliver("1-inbox", msg(i, "alex@example.com"))
	}
	b := startBridge(t, f, t.TempDir(), "alex@example.com")
	f.Inject(mailflaretest.Fault{Op: "download", Nth: 70, Status: 429, RetryAfter: "1"})
	f.Inject(mailflaretest.Fault{Op: "Email/query", Status: 429, RetryAfter: "1"})
	b.login("alex@example.com", "pw")
	if n := f.DownloadCount(); n != 120 {
		t.Fatalf("%d downloads for 120 messages", n)
	}
	f.Deliver("1-inbox", msg(500, "alex@example.com"))
	inj := f.Inject(mailflaretest.Fault{Op: "Email/changes", Status: 429, RetryAfter: "1"})
	b.poll("alex@example.com")
	if inj.Struck() != 1 {
		t.Fatalf("struck %d", inj.Struck())
	}
	cl := b.imap("alex@example.com", "pw")
	if v := view(t, cl, "INBOX", false); len(v.uids) != 121 || len(v.dups) != 0 {
		t.Fatalf("%d messages, dups %v", len(v.uids), v.dups)
	}
}

// Logging in and out many times leaves no goroutines or connections behind.
func TestRepeatedReconnectsDontLeak(t *testing.T) {
	e := newPartialEnv(t, 3)
	cycle := func() {
		cl, err := e.b.dialIMAP(nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := cl.Login("alex@example.com", "pw").Wait(); err != nil {
			t.Fatal(err)
		}
		if _, err := cl.Select("INBOX", nil).Wait(); err != nil {
			t.Fatal(err)
		}
		cl.Logout().Wait()
		cl.Close()
		sm := e.b.smtp("alex@example.com", "pw")
		sm.Quit()
	}
	for range 5 { // warm up pools
		cycle()
	}
	waitFor(t, "sessions to settle", func() bool { return e.b.srv.gluon.GetOpenSessionCount() <= 1 })
	base, baseFDs := runtime.NumGoroutine(), openFDs()
	for range 60 {
		cycle()
	}
	waitFor(t, "sessions to close", func() bool { return e.b.srv.gluon.GetOpenSessionCount() <= 1 })
	waitFor(t, fmt.Sprintf("goroutines to settle (base %d)", base), func() bool { return runtime.NumGoroutine() <= base+10 })
	if baseFDs >= 0 {
		waitFor(t, fmt.Sprintf("file descriptors to settle (base %d)", baseFDs), func() bool { return openFDs() <= baseFDs+10 })
	}
}

// openFDs counts this process's open file descriptors (-1 where /proc isn't available).
func openFDs() int {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return -1
	}
	return len(entries)
}
