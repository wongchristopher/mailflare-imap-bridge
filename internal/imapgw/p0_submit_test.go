package imapgw

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-smtp"

	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

// P0: Mailflare's EmailSubmission/set has no idempotency key, so the bridge can never
// promise exactly-once delivery. What it must do: never repeat a submission that may
// have gone out (no internal retry), find out when it can whether the message was sent
// (Mailflare removes a draft it sent), and recognise the mail app's retry of a message
// whose fate was unknown, instead of sending it again. Two intentional sends are never
// merged.

func submitEnv(t *testing.T) (*bridge, *mailflaretest.Server) {
	t.Helper()
	fastBackoff(t)
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	t.Cleanup(f.Close)
	b := startBridge(t, f, t.TempDir(), "alex@example.com")
	b.login("alex@example.com", "pw")
	return b, f
}

func outgoing(n int, withID bool) []byte {
	h := fmt.Sprintf("From: alex@example.com\r\nTo: far@example.org\r\nSubject: ambiguous %d\r\nDate: Mon, 1 Jun 2026 10:00:00 +0000\r\n", n)
	if withID {
		h += fmt.Sprintf("Message-ID: <amb%d@client>\r\n", n)
	}
	return []byte(h + "\r\nhello\r\n")
}

// sendLikeAClient sends raw and, like a mail app's outbox, tries again after a 4xx
// (at most tries times). It returns the last SMTP error.
func sendLikeAClient(t *testing.T, b *bridge, raw []byte, tries int) error {
	t.Helper()
	var err error
	for range tries {
		c := b.smtp("alex@example.com", "pw")
		err = c.SendMail("alex@example.com", []string{"far@example.org"}, bytes.NewReader(raw))
		if err == nil || codeOf(err)/100 != 4 {
			return err
		}
	}
	return err
}

func codeOf(err error) int {
	if se, ok := err.(*smtp.SMTPError); ok {
		return se.Code
	}
	return 0
}

func drafts(f *mailflaretest.Server) int { return len(f.EmailIDs("1-drafts")) }

// Mailflare sends, then the answer is lost: the client must not end up sending twice.
func TestSubmitResponseLost(t *testing.T) {
	b, f := submitEnv(t)
	f.Inject(mailflaretest.Fault{Op: "EmailSubmission/set", Phase: mailflaretest.AfterCommit, Drop: true})
	if err := sendLikeAClient(t, b, outgoing(1, true), 3); err != nil {
		t.Fatalf("send: %v", err)
	}
	if n := len(f.Submissions()); n != 1 {
		t.Fatalf("%d submissions: the message went out %d times", n, n)
	}
	if drafts(f) != 0 {
		t.Fatal("draft left behind")
	}
	// Sent shows it exactly once (Mailflare's copy: the bridge never learned its id).
	b.poll("alex@example.com")
	cl := b.imap("alex@example.com", "pw")
	if s := view(t, cl, "Sent", false); len(s.uids) != 1 {
		t.Fatalf("Sent has %d messages", len(s.uids))
	}
}

// The answer is lost and Mailflare can't be asked right away either: the client gets a
// temporary failure, and its retry is recognised and answered without a second send.
func TestSubmitResponseLostAndUnresolved(t *testing.T) {
	b, f := submitEnv(t)
	f.Inject(mailflaretest.Fault{Op: "EmailSubmission/set", Phase: mailflaretest.AfterCommit, Drop: true})
	f.Inject(mailflaretest.Fault{Op: "Email/get", Status: 503, Times: 3})
	c := b.smtp("alex@example.com", "pw")
	err := c.SendMail("alex@example.com", []string{"far@example.org"}, bytes.NewReader(outgoing(2, true)))
	if codeOf(err) != 451 {
		t.Fatalf("unknown outcome: %v, want 451", err)
	}
	f.ClearFaults()
	if err := sendLikeAClient(t, b, outgoing(2, true), 2); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if n := len(f.Submissions()); n != 1 {
		t.Fatalf("%d submissions after the retry", n)
	}
}

// The submission never reached Mailflare: the draft is removed and the retry sends once.
func TestSubmitNotCommitted(t *testing.T) {
	b, f := submitEnv(t)
	f.Inject(mailflaretest.Fault{Op: "EmailSubmission/set", Drop: true})
	c := b.smtp("alex@example.com", "pw")
	if err := c.SendMail("alex@example.com", []string{"far@example.org"}, bytes.NewReader(outgoing(3, true))); codeOf(err) != 451 {
		t.Fatalf("first attempt: %v, want 451", err)
	}
	if len(f.Submissions()) != 0 || drafts(f) != 0 {
		t.Fatalf("after a failed send: %d submissions, %d drafts", len(f.Submissions()), drafts(f))
	}
	if err := sendLikeAClient(t, b, outgoing(3, true), 1); err != nil {
		t.Fatal(err)
	}
	if n := len(f.Submissions()); n != 1 {
		t.Fatalf("%d submissions", n)
	}
}

// A 5xx after Mailflare acted is as ambiguous as a lost answer.
func TestSubmitServerErrorAfterCommit(t *testing.T) {
	b, f := submitEnv(t)
	f.Inject(mailflaretest.Fault{Op: "EmailSubmission/set", Phase: mailflaretest.AfterCommit, Status: 502})
	if err := sendLikeAClient(t, b, outgoing(4, true), 3); err != nil {
		t.Fatalf("send: %v", err)
	}
	if n := len(f.Submissions()); n != 1 {
		t.Fatalf("%d submissions", n)
	}
}

// The bridge itself never repeats a submission request.
func TestSubmitNoInternalRetry(t *testing.T) {
	b, f := submitEnv(t)
	inj := f.Inject(mailflaretest.Fault{Op: "EmailSubmission/set", Status: 503, Times: -1})
	c := b.smtp("alex@example.com", "pw")
	c.SendMail("alex@example.com", []string{"far@example.org"}, bytes.NewReader(outgoing(5, true)))
	if inj.Struck() != 1 {
		t.Fatalf("EmailSubmission/set sent %d times for one SMTP DATA", inj.Struck())
	}
}

// Two intentional sends of the same content are two messages, whether or not the client
// gave them Message-IDs, sequentially or at the same time.
func TestSubmitIdenticalIntentionalSends(t *testing.T) {
	b, f := submitEnv(t)
	for _, withID := range []bool{false, true} {
		before := len(f.Submissions())
		raw := outgoing(6, withID)
		for range 2 {
			if err := sendLikeAClient(t, b, raw, 1); err != nil {
				t.Fatal(err)
			}
		}
		if n := len(f.Submissions()) - before; n != 2 {
			t.Fatalf("withID=%v: %d submissions for 2 sends", withID, n)
		}
	}
	before := len(f.Submissions())
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- sendLikeAClient(t, b, outgoing(7, false), 1)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := len(f.Submissions()) - before; n != 4 {
		t.Fatalf("%d submissions for 4 concurrent sends", n)
	}
	// After the hold, Sent shows each intentional send once.
	c := b.conn("alex@example.com")
	now := time.Now().Add(sentHold + time.Minute)
	c.now = func() time.Time { return now }
	b.poll("alex@example.com")
	b.poll("alex@example.com")
	cl := b.imap("alex@example.com", "pw")
	s := view(t, cl, "Sent", false)
	if len(s.uids) != len(f.Submissions()) {
		t.Fatalf("Sent has %d messages for %d sends", len(s.uids), len(f.Submissions()))
	}
}

// A message whose fate is unknown doesn't block a different message.
func TestSubmitDoubtIsPerMessage(t *testing.T) {
	b, f := submitEnv(t)
	f.Inject(mailflaretest.Fault{Op: "EmailSubmission/set", Phase: mailflaretest.AfterCommit, Drop: true})
	f.Inject(mailflaretest.Fault{Op: "Email/get", Status: 503, Times: 3})
	sendLikeAClient(t, b, outgoing(8, true), 1)
	f.ClearFaults()
	if err := sendLikeAClient(t, b, outgoing(9, true), 1); err != nil {
		t.Fatal(err)
	}
	if n := len(f.Submissions()); n != 2 {
		t.Fatalf("%d submissions", n)
	}
	got := f.Submissions()[1]
	if !strings.Contains(string(got.Original), "ambiguous 9") {
		t.Fatal("second message not sent")
	}
}

// Restart between the send and the client's APPEND to Sent: the bridge forgot the
// submission, so Sent shows Mailflare's copy once and the late APPEND is refused, not
// added as a second copy.
func TestSubmitRestartBeforeSentAppend(t *testing.T) {
	b, f := submitEnv(t)
	raw := clientMessage(1, true)
	c := b.smtp("alex@example.com", "pw")
	if err := c.SendMail("alex@example.com", []string{"far@example.org"}, bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	dir := b.dir
	b.stop()
	b = startBridge(t, f, dir, "alex@example.com")
	b.login("alex@example.com", "pw")
	b.poll("alex@example.com")
	cl := b.imap("alex@example.com", "pw")
	app := cl.Append("Sent", int64(len(raw)), &imap.AppendOptions{Flags: []imap.Flag{imap.FlagSeen}})
	app.Write(raw)
	app.Close()
	if _, err := app.Wait(); err == nil {
		t.Fatal("APPEND to Sent accepted with no submission on record")
	}
	b.poll("alex@example.com")
	if s := view(t, cl, "Sent", false); len(s.uids) != 1 {
		t.Fatalf("Sent has %d messages", len(s.uids))
	}
	if len(f.Submissions()) != 1 {
		t.Fatal("restart re-sent")
	}
}

// Two sessions retrying the same unresolved message at once: both find the draft still
// in Drafts, but only one may send it again; the other waits for that answer.
func TestSubmitConcurrentRetries(t *testing.T) {
	b, f := submitEnv(t)
	f.Inject(mailflaretest.Fault{Op: "EmailSubmission/set", Drop: true})  // not sent
	f.Inject(mailflaretest.Fault{Op: "Email/get", Status: 503, Times: 3}) // and can't be checked
	raw := outgoing(10, true)
	if err := sendLikeAClient(t, b, raw, 1); codeOf(err) != 451 {
		t.Fatalf("first attempt: %v, want 451", err)
	}
	f.ClearFaults()
	gate := mailflaretest.NewGate()
	f.Inject(mailflaretest.Fault{Op: "Email/get", Phase: mailflaretest.AfterCommit, Gate: gate}) // both checks read "still in Drafts", then wait
	errs := make(chan error, 2)
	retry := func() { errs <- sendLikeAClient(t, b, raw, 1) }
	go retry()
	recv(t, "the first draft check", gate.Reached())
	go retry()
	for i := 0; i < 100 && gate.Arrived() < 2; i++ { // a second check would arrive at once
		time.Sleep(5 * time.Millisecond)
	}
	gate.Release()
	for range 2 {
		if err := recv(t, "a retry", errs); err != nil {
			t.Fatalf("retry: %v", err)
		}
	}
	if n := len(f.Submissions()); n != 1 {
		t.Fatalf("%d submissions: the message went out %d times", n, n)
	}
	if drafts(f) != 0 {
		t.Fatal("draft left behind")
	}
}

// A doubt older than its retention is forgotten at lookup, not only when another doubt
// is added: an identical message sent days later is a new message.
func TestDoubtExpiresAtLookup(t *testing.T) {
	var tr doubtTracker
	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	tr.add("k", "draft1", t0)
	if _, ok := tr.get("k", t0.Add(doubtTTL-time.Minute)); !ok {
		t.Fatal("doubt forgotten too early")
	}
	if _, ok := tr.get("k", t0.Add(doubtTTL+time.Minute)); ok {
		t.Fatal("a doubt past its retention still suppresses a send")
	}
}
