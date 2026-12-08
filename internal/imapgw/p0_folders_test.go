package imapgw

import (
	"slices"
	"testing"

	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

// P0: a Mailbox/get answer that leaves out a user folder must not delete that folder
// (and every message in it) from every client. A folder really deleted in Mailflare
// still goes away.

// userFolderEnv: INBOX with 3 messages and a user folder "Projects" with 4, synced.
func userFolderEnv(t *testing.T) (*bridge, *mailflaretest.Server, []string, mailboxView) {
	t.Helper()
	fastBackoff(t)
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	t.Cleanup(f.Close)
	f.AddFolder("1-projects", "Projects", "1")
	var inbox []string
	for i := range 3 {
		inbox = append(inbox, f.Deliver("1-inbox", msg(i, "alex@example.com")))
	}
	for i := range 4 {
		f.Deliver("1-projects", msg(100+i, "alex@example.com"))
	}
	b := startBridge(t, f, t.TempDir(), "alex@example.com")
	b.login("alex@example.com", "pw")
	seen := view(t, b.imap("alex@example.com", "pw"), "Projects", false)
	if len(seen.uids) != 4 {
		t.Fatalf("setup: Projects has %d messages", len(seen.uids))
	}
	return b, f, inbox, seen
}

func dropFolder(id string) func(string, map[string]any) {
	return func(_ string, r map[string]any) {
		list, _ := r["list"].([]map[string]any)
		r["list"] = slices.DeleteFunc(slices.Clone(list), func(m map[string]any) bool { return m["id"] == id })
	}
}

// Poll: the folder list comes back without "Projects" (every time, until the fault is
// removed); the folder and its messages stay, UIDs unchanged.
func TestPollMailboxListOmitsUserFolder(t *testing.T) {
	b, f, inbox, seen := userFolderEnv(t)
	f.Move(inbox[0], "1-archive") // a mailbox change, so the poll re-reads the folders
	inj := f.Inject(mailflaretest.Fault{Op: "Mailbox/get", Phase: mailflaretest.AfterCommit, Times: -1, Mutate: dropFolder("1-projects")})
	// No poll can succeed while Mailflare keeps answering this way: wait for several
	// attempts (each is a folder listing plus the check of the missing folder).
	b.conn("alex@example.com").PollNow()
	waitFor(t, "repeated polls", func() bool { return inj.Struck() >= 6 })
	cl := b.imap("alex@example.com", "pw")
	now := view(t, cl, "Projects", false)
	if len(now.uids) != 4 || now.uidValidity != seen.uidValidity {
		t.Fatalf("Projects: %d messages, UIDVALIDITY %d -> %d", len(now.uids), seen.uidValidity, now.uidValidity)
	}
	// Once Mailflare answers fully again, the sync carries on (the move is applied).
	inj.Remove()
	b.poll("alex@example.com")
	if a := view(t, cl, "Archive", false); len(a.uids) != 1 {
		t.Fatalf("Archive has %d messages after recovery", len(a.uids))
	}
}

// The same during a full resync.
func TestResyncMailboxListOmitsUserFolder(t *testing.T) {
	b, f, inbox, seen := userFolderEnv(t)
	inj := f.Inject(mailflaretest.Fault{Op: "Mailbox/get", Phase: mailflaretest.AfterCommit, Times: 3, Mutate: dropFolder("1-projects")})
	resync(b, inbox[0])
	if inj.Struck() == 0 {
		t.Fatal("fault never struck")
	}
	now := view(t, b.imap("alex@example.com", "pw"), "Projects", false)
	if len(now.uids) != 4 || now.uidValidity != seen.uidValidity {
		t.Fatalf("Projects: %d messages, UIDVALIDITY %d -> %d", len(now.uids), seen.uidValidity, now.uidValidity)
	}
	for id, uid := range now.byMsgID {
		if seen.byMsgID[id] != uid {
			t.Fatalf("%s: UID %d -> %d", id, seen.byMsgID[id], uid)
		}
	}
}

// A folder really deleted in Mailflare (its mail moved out first, as Mailflare requires)
// is deleted for clients too.
func TestUserFolderReallyDeleted(t *testing.T) {
	b, f, _, _ := userFolderEnv(t)
	for _, id := range f.EmailIDs("1-projects") {
		f.Move(id, "1-archive")
	}
	f.DeleteFolder("1-projects")
	b.poll("alex@example.com")
	b.poll("alex@example.com")
	cl := b.imap("alex@example.com", "pw")
	list, err := cl.List("", "*", nil).Collect()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range list {
		if m.Mailbox == "Projects" {
			t.Fatal("deleted folder still listed")
		}
	}
	if a := view(t, cl, "Archive", false); len(a.uids) != 4 {
		t.Fatalf("Archive has %d messages", len(a.uids))
	}
}
