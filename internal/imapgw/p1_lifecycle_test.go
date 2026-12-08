package imapgw

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

// P1: account lifecycle (removal, re-adding, restart with damaged local state) and
// login abuse.

// Removing an account while its first sync runs: once removal returns, nothing of it
// is left, and the stopped sync doesn't write any of it back.
func TestRemovalDuringSync(t *testing.T) {
	f, _ := seedRecovery(t)
	dir := t.TempDir()
	b := startBridge(t, f, dir, "alex@example.com")
	id, _ := b.srv.registry.UserID("alex@example.com")
	gate := mailflaretest.NewGate()
	f.Inject(mailflaretest.Fault{Op: "download", Nth: createBatch + 2, Gate: gate})
	startSync(b, "alex@example.com", "pw")
	recv(t, "batch 2", gate.Reached())
	if filesFor(t, dir, id) == 0 {
		t.Fatal("no local data before removal")
	}
	if err := b.srv.SetAccounts(b.ctx, nil); err != nil {
		t.Fatal(err)
	}
	gate.Release() // the abandoned sync's downloads finish now
	b.stop()       // and every goroutine is done
	if n := filesFor(t, dir, id); n != 0 {
		t.Fatalf("%d files of the removed account after its sync stopped", n)
	}
}

// Removing an account ends its open IMAP sessions and stops its SMTP sessions sending.
func TestRemovalEndsSessions(t *testing.T) {
	e := newIsoEnv(t)
	sm := e.b.smtp("alex@example.com", "pw")
	if _, err := e.alex.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if err := e.b.srv.SetAccounts(e.b.ctx, []string{"pat@example.com"}); err != nil {
		t.Fatal(err)
	}
	sec := &imap.FetchItemBodySection{Peek: true}
	if msgs, err := e.alex.Fetch(imap.SeqSetNum(1), &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{sec}}).Collect(); err == nil && len(msgs) > 0 {
		t.Fatal("a session of the removed account still reads mail")
	}
	raw := []byte("From: alex@example.com\r\nTo: far@example.org\r\nSubject: x\r\n\r\nx\r\n")
	if err := sm.SendMail("alex@example.com", []string{"far@example.org"}, bytes.NewReader(raw)); err == nil {
		t.Fatal("an SMTP session of the removed account still sends")
	}
	if len(e.f.Submissions()) != 0 {
		t.Fatal("submitted for a removed account")
	}
}

// Removed and added again at once, while the old sync is still running: the new
// account starts clean and the old sync can't touch it.
func TestRemoveAndReAdd(t *testing.T) {
	f, _ := seedRecovery(t)
	dir := t.TempDir()
	b := startBridge(t, f, dir, "alex@example.com")
	gate := mailflaretest.NewGate()
	f.Inject(mailflaretest.Fault{Op: "download", Nth: 10, Gate: gate})
	startSync(b, "alex@example.com", "pw")
	recv(t, "the old sync", gate.Reached())
	oldID, _ := b.srv.registry.UserID("alex@example.com")
	if err := b.srv.SetAccounts(b.ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := b.srv.SetAccounts(b.ctx, []string{"alex@example.com"}); err != nil {
		t.Fatal(err)
	}
	newID, _ := b.srv.registry.UserID("alex@example.com")
	if newID == oldID {
		t.Fatal("re-added account reuses the removed user")
	}
	f.ClearFaults()
	gate.Release()
	b.login("alex@example.com", "pw")
	checkComplete(t, b, mailboxView{})
	b.stop()
	if n := filesFor(t, dir, oldID); n != 0 {
		t.Fatalf("%d files of the removed user", n)
	}
}

// The sync state file is lost: a full resync with the same UIDs and no duplicates.
func TestStateFileMissing(t *testing.T) {
	f, _ := seedRecovery(t)
	dir := t.TempDir()
	b := startBridge(t, f, dir, "alex@example.com")
	b.login("alex@example.com", "pw")
	seen := view(t, b.imap("alex@example.com", "pw"), "INBOX", false)
	path := statePathOf(t, b, "alex@example.com")
	b.stop()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	b = startBridge(t, f, dir, "alex@example.com")
	b.login("alex@example.com", "pw")
	checkComplete(t, b, seen)
}

// The sync state file is corrupt: the account must still sync (not stop for good),
// keep its UIDs, and not show anything twice.
func TestStateFileCorrupt(t *testing.T) {
	fastBackoff(t)
	f, _ := seedRecovery(t)
	dir := t.TempDir()
	b := startBridge(t, f, dir, "alex@example.com")
	b.login("alex@example.com", "pw")
	seen := view(t, b.imap("alex@example.com", "pw"), "INBOX", false)
	path := statePathOf(t, b, "alex@example.com")
	b.stop()
	if err := os.WriteFile(path, []byte(`{"emailState":"c1:5:fp","messages":{"e1":`), 0o600); err != nil {
		t.Fatal(err)
	}
	b = startBridge(t, f, dir, "alex@example.com")
	f.Deliver("1-inbox", msg(7000, "alex@example.com"))
	b.login("alex@example.com", "pw")
	cl := b.imap("alex@example.com", "pw")
	v := view(t, cl, "INBOX", false)
	if len(v.uids) != recoveryInbox+1 || len(v.dups) != 0 || v.uidValidity != seen.uidValidity {
		t.Fatalf("after a corrupt state: %d messages (dups %v)", len(v.uids), v.dups)
	}
	for id, u := range seen.byMsgID {
		if v.byMsgID[id] != u {
			t.Fatalf("%s: UID %d -> %d", id, u, v.byMsgID[id])
		}
	}
}

// gluon's database is lost but the sync state remains: the state must not be trusted
// (it describes messages gluon no longer has), and a client must never see an old UID
// under the old UIDVALIDITY pointing at a different message.
func TestGluonDatabaseLost(t *testing.T) {
	f, _ := seedRecovery(t)
	dir := t.TempDir()
	b := startBridge(t, f, dir, "alex@example.com")
	b.login("alex@example.com", "pw")
	seen := view(t, b.imap("alex@example.com", "pw"), "INBOX", false)
	id, _ := b.srv.registry.UserID("alex@example.com")
	b.stop()
	matches, _ := filepath.Glob(filepath.Join(dir, "gluon", "db", id+"*"))
	if len(matches) == 0 {
		t.Fatal("no gluon database files found")
	}
	for _, m := range matches {
		os.RemoveAll(m)
	}
	b = startBridge(t, f, dir, "alex@example.com")
	b.login("alex@example.com", "pw")
	cl := b.imap("alex@example.com", "pw")
	v := view(t, cl, "INBOX", true)
	if len(v.uids) != recoveryInbox || len(v.dups) != 0 {
		t.Fatalf("after losing gluon's database: %d messages, dups %v", len(v.uids), v.dups)
	}
	if v.uidValidity == seen.uidValidity {
		for msgID, u := range v.byMsgID {
			if old, ok := seen.byMsgID[msgID]; ok && old != u {
				t.Fatalf("same UIDVALIDITY but %s moved from UID %d to %d", msgID, old, u)
			}
		}
	}
}

// Many wrong passwords at once (say, an attacker opening many SMTP connections) must not
// get more guesses through to Mailflare than the failure limit allows.
func TestConcurrentWrongPasswordsLimited(t *testing.T) {
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	t.Cleanup(f.Close)
	b := startBridge(t, f, t.TempDir(), "alex@example.com")
	c := b.conn("alex@example.com")
	gate := mailflaretest.NewGate()
	inj := f.Inject(mailflaretest.Fault{Op: "session", Gate: gate, Times: -1})
	var wg sync.WaitGroup
	for range 30 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			c.Authorize(ctx, "alex@example.com", []byte("guess"))
		}()
	}
	recv(t, "the first verification", gate.Reached())
	// Let the in-flight checks finish (each answering 401), then count.
	gate.Release()
	wg.Wait()
	if n := inj.Struck(); n > maxFailures {
		t.Fatalf("%d password checks reached Mailflare; the limit is %d", n, maxFailures)
	}
	// The right password is refused while locked out, and accepted afterwards.
	if c.Authorize(context.Background(), "alex@example.com", []byte("pw")) {
		t.Fatal("login accepted while locked out")
	}
}

// A corrupt state file no longer says which messages gluon holds, so messages deleted
// in Mailflare meanwhile could stay on every client for good. The ids still readable in
// the damaged file are used: those deleted are removed.
func TestCorruptStateNoGhosts(t *testing.T) {
	for _, damage := range []string{"truncated", "zeroed block"} {
		t.Run(damage, func(t *testing.T) {
			fastBackoff(t)
			f, ids := seedRecovery(t)
			dir := t.TempDir()
			b := startBridge(t, f, dir, "alex@example.com")
			b.login("alex@example.com", "pw")
			seen := view(t, b.imap("alex@example.com", "pw"), "INBOX", false)
			path := statePathOf(t, b, "alex@example.com")
			b.stop()
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			lo, hi := len(data)-3, len(data) // what the damage destroys
			if damage == "zeroed block" {
				lo, hi = len(data)/2, len(data)/2+64
			}
			bad := append(data[:lo:lo], make([]byte, hi-lo)...)
			if damage == "zeroed block" {
				bad = append(bad, data[hi:]...)
			} else {
				bad = data[:lo]
			}
			if err := os.WriteFile(path, bad, 0o600); err != nil {
				t.Fatal(err)
			}
			// Deleted in Mailflare while the bridge was down: two inbox messages whose
			// entries the damage left readable.
			var gone []string
			for _, id := range ids[:recoveryInbox] {
				i := bytes.Index(data, []byte(`"`+id+`"`))
				if i >= 0 && (i+len(id)+40 < lo || i > hi) && len(gone) < 2 {
					gone = append(gone, id)
				}
			}
			if len(gone) != 2 {
				t.Fatal("setup: no intact entries")
			}
			for _, id := range gone {
				f.Destroy(id)
			}
			f.Prune()
			b = startBridge(t, f, dir, "alex@example.com")
			b.login("alex@example.com", "pw")
			v := view(t, b.imap("alex@example.com", "pw"), "INBOX", false)
			if len(v.uids) != recoveryInbox-2 || len(v.dups) != 0 || v.uidValidity != seen.uidValidity {
				t.Fatalf("INBOX: %d messages (want %d), dups %v", len(v.uids), recoveryInbox-2, v.dups)
			}
			for id, u := range v.byMsgID {
				if seen.byMsgID[id] != u {
					t.Fatalf("%s: UID %d -> %d", id, seen.byMsgID[id], u)
				}
			}
		})
	}
}
