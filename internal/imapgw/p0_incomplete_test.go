package imapgw

import (
	"testing"
	"time"

	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

// P0: an incomplete, failed or malformed answer from Mailflare during a full resync or a
// poll must never be read as "these messages are gone" (which would expunge them from
// every client and give them new UIDs later), and must never let the sync state move
// past changes that were not applied.

func fastBackoff(t *testing.T) {
	t.Helper()
	first, maxB := firstErrorBackof, maxErrorBackoff
	firstErrorBackof, maxErrorBackoff = 10*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { firstErrorBackof, maxErrorBackoff = first, maxB })
}

// incompleteEnv: 260 inbox messages synced and seen by a client.
func incompleteEnv(t *testing.T) (*bridge, *mailflaretest.Server, []string, mailboxView) {
	t.Helper()
	fastBackoff(t)
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	t.Cleanup(f.Close)
	var ids []string
	for i := range 260 {
		ids = append(ids, f.Deliver("1-inbox", msg(i, "alex@example.com")))
	}
	b := startBridge(t, f, t.TempDir(), "alex@example.com")
	b.login("alex@example.com", "pw")
	cl := b.imap("alex@example.com", "pw")
	seen := view(t, cl, "INBOX", false)
	if len(seen.uids) != 260 {
		t.Fatalf("setup: %d messages", len(seen.uids))
	}
	return b, f, ids, seen
}

// unchanged checks the client still sees exactly the same messages under the same UIDs.
func unchanged(t *testing.T, b *bridge, seen mailboxView, want int) {
	t.Helper()
	cl := b.imap("alex@example.com", "pw")
	now := view(t, cl, "INBOX", false)
	if len(now.uids) != want || len(now.dups) != 0 || now.uidValidity != seen.uidValidity {
		t.Fatalf("client sees %d messages (want %d), dups %v, UIDVALIDITY %d -> %d", len(now.uids), want, now.dups, seen.uidValidity, now.uidValidity)
	}
	for id, uid := range now.byMsgID {
		if old, ok := seen.byMsgID[id]; ok && old != uid {
			t.Fatalf("%s: UID %d -> %d", id, old, uid)
		}
	}
}

// forgetChanges makes Mailflare unable to list changes since the bridge's state (its
// change log is pruned past it), so the next poll is a full resync.
func forgetChanges(f *mailflaretest.Server, anyID string) {
	e, _ := f.Email(anyID)
	f.SetFlags(anyID, e.Seen, e.Flagged) // a change after the bridge's state, then prune it
	f.Prune()
}

// resync forces a full resync and waits for it to succeed.
func resync(b *bridge, anyID string) {
	b.t.Helper()
	calls := b.f.CallCount("Email/query")
	forgetChanges(b.f, anyID)
	b.poll("alex@example.com")
	if b.f.CallCount("Email/query") == calls {
		b.t.Fatal("no full resync happened")
	}
}

// A page of the listing fails outright: nothing is deleted, the resync retries.
func TestResyncPageFails(t *testing.T) {
	b, f, ids, seen := incompleteEnv(t)
	inj := f.Inject(mailflaretest.Fault{Op: "Email/query", Nth: 2, Times: 3, Status: 503})
	resync(b, ids[0])
	if inj.Struck() != 3 {
		t.Fatalf("fault struck %d times", inj.Struck())
	}
	unchanged(t, b, seen, 260)
}

// A page comes back short (the total says there is more): not the end of the folder.
func TestResyncTruncatedPage(t *testing.T) {
	b, f, ids, seen := incompleteEnv(t)
	f.Inject(mailflaretest.Fault{Op: "Email/query", Nth: 2, Phase: mailflaretest.AfterCommit, Mutate: func(_ string, r map[string]any) {
		ids := r["ids"].([]string)
		r["ids"] = ids[:10]
	}})
	resync(b, ids[0])
	unchanged(t, b, seen, 260)
}

// A short page without a total: nothing says the folder is complete.
func TestResyncTruncatedPageNoTotal(t *testing.T) {
	b, f, ids, seen := incompleteEnv(t)
	f.Inject(mailflaretest.Fault{Op: "Email/query", Nth: 2, Phase: mailflaretest.AfterCommit, Mutate: func(_ string, r map[string]any) {
		r["ids"] = r["ids"].([]string)[:10]
		delete(r, "total")
	}})
	f.Inject(mailflaretest.Fault{Op: "Email/query", Nth: 1, Phase: mailflaretest.AfterCommit, Mutate: func(_ string, r map[string]any) {
		delete(r, "total")
	}})
	resync(b, ids[0])
	unchanged(t, b, seen, 260)
}

// Messages leave the folder while it is being listed page by page: the positions shift,
// and the messages that slide across a page boundary must not be skipped.
func TestResyncListingShifts(t *testing.T) {
	b, f, ids, seen := incompleteEnv(t)
	gate := mailflaretest.NewGate()
	f.Inject(mailflaretest.Fault{Op: "Email/query", Nth: 2, Gate: gate})
	forgetChanges(f, ids[0])
	b.conn("alex@example.com").PollNow()
	recv(t, "page 2", gate.Reached())
	// Newest first: ids[259..60] were on page 1. Three of them go to the archive.
	f.Move(ids[250], "1-archive")
	f.Move(ids[200], "1-archive")
	f.Destroy(ids[100])
	gate.Release()
	b.poll("alex@example.com")
	b.poll("alex@example.com")
	unchanged(t, b, seen, 257)
	cl := b.imap("alex@example.com", "pw")
	if a := view(t, cl, "Archive", false); len(a.uids) != 2 {
		t.Fatalf("archive has %d", len(a.uids))
	}
}

// The same shift during the very first sync: nothing may be left out for good.
func TestInitialSyncListingShifts(t *testing.T) {
	fastBackoff(t)
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	t.Cleanup(f.Close)
	var ids []string
	for i := range 260 {
		ids = append(ids, f.Deliver("1-inbox", msg(i, "alex@example.com")))
	}
	b := startBridge(t, f, t.TempDir(), "alex@example.com")
	gate := mailflaretest.NewGate()
	f.Inject(mailflaretest.Fault{Op: "Email/query", Nth: 2, Gate: gate})
	c := b.conn("alex@example.com")
	synced := c.Synced()
	startSync(b, "alex@example.com", "pw")
	recv(t, "page 2", gate.Reached())
	f.Destroy(ids[255])
	f.Destroy(ids[254])
	newID := f.Deliver("1-inbox", msg(5000, "alex@example.com")) // and one arrives at the top
	gate.Release()
	recv(t, "first sync", synced)
	b.poll("alex@example.com")
	cl := b.imap("alex@example.com", "pw")
	v := view(t, cl, "INBOX", false)
	if len(v.uids) != 259 || len(v.dups) != 0 {
		t.Fatalf("after the first sync: %d messages (want 259), dups %v", len(v.uids), v.dups)
	}
	if _, ok := v.byMsgID["m5000@example.org"]; !ok {
		t.Fatalf("new message %s missing", newID)
	}
}

// Email/get leaves out emails it was asked for (without listing them as notFound): the
// poll must not move its state past them.
func TestPollIncompleteEmailGet(t *testing.T) {
	b, f, _, seen := incompleteEnv(t)
	var fresh []string
	for i := range 5 {
		fresh = append(fresh, f.Deliver("1-inbox", msg(300+i, "alex@example.com")))
	}
	f.Inject(mailflaretest.Fault{Op: "Email/get", Phase: mailflaretest.AfterCommit, Mutate: func(_ string, r map[string]any) {
		if list, ok := r["list"].([]map[string]any); ok && len(list) > 2 {
			r["list"] = list[2:]
		}
	}})
	b.poll("alex@example.com")
	b.poll("alex@example.com")
	unchanged(t, b, seen, 265)
}

// An email without any mailbox (malformed) is not a message that left the address.
func TestPollEmailWithoutMailbox(t *testing.T) {
	b, f, ids, seen := incompleteEnv(t)
	f.SetFlags(ids[0], true, false) // makes it show up in the next poll
	f.Inject(mailflaretest.Fault{Op: "Email/get", Phase: mailflaretest.AfterCommit, Mutate: func(_ string, r map[string]any) {
		for _, e := range r["list"].([]map[string]any) {
			delete(e, "mailboxIds")
		}
	}})
	b.poll("alex@example.com")
	b.poll("alex@example.com")
	unchanged(t, b, seen, 260)
}

// Mailbox/get comes back without the address's folders: they were not deleted.
func TestPollMailboxListMissing(t *testing.T) {
	b, f, ids, seen := incompleteEnv(t)
	f.Move(ids[0], "1-archive") // a mailbox change, so the poll re-reads the folders
	f.Inject(mailflaretest.Fault{Op: "Mailbox/get", Phase: mailflaretest.AfterCommit, Mutate: func(_ string, r map[string]any) {
		r["list"] = []map[string]any{}
	}})
	b.poll("alex@example.com")
	b.poll("alex@example.com")
	unchanged(t, b, seen, 259)
}

// Email/changes answers with an empty new state: the poll must not lose its place.
func TestPollEmptyNewState(t *testing.T) {
	b, f, _, seen := incompleteEnv(t)
	f.Deliver("1-inbox", msg(400, "alex@example.com"))
	f.Inject(mailflaretest.Fault{Op: "Email/changes", Phase: mailflaretest.AfterCommit, Mutate: func(m string, r map[string]any) {
		if m == "Email/changes" {
			r["newState"] = ""
			r["created"] = []string{}
		}
	}})
	downloads := f.DownloadCount()
	b.poll("alex@example.com")
	b.poll("alex@example.com")
	unchanged(t, b, seen, 261)
	if n := f.DownloadCount() - downloads; n > 1 {
		t.Fatalf("%d downloads: the bad state forced a full re-download", n)
	}
}
