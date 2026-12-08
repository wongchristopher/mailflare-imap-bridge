package imapgw

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

// P0: an initial sync interrupted at any stage (listing, downloading, inserting into
// gluon, persisting its checkpoint) resumes on restart with every message exactly once,
// UIDVALIDITY and every UID a client already saw unchanged, and without downloading
// again what was already stored.

const (
	recoveryInbox   = 260 // two Email/query pages (200 + 60)
	recoveryArchive = 20
	recoveryTotal   = recoveryInbox + recoveryArchive // six create batches (checkpoints) of 50
)

func seedRecovery(t *testing.T) (*mailflaretest.Server, []string) {
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	t.Cleanup(f.Close)
	var ids []string
	for i := range recoveryInbox {
		ids = append(ids, f.Deliver("1-inbox", msg(i, "alex@example.com")))
	}
	for i := range recoveryArchive {
		ids = append(ids, f.Deliver("1-archive", msg(1000+i, "alex@example.com")))
	}
	return f, ids
}

// startSync starts the first sync in the background (as the first client login does).
func startSync(b *bridge, addr, pass string) {
	ctx, cancel := context.WithCancel(b.ctx)
	b.t.Cleanup(cancel)
	go b.conn(addr).Authorize(ctx, addr, []byte(pass))
}

func statePathOf(t *testing.T, b *bridge, addr string) string {
	t.Helper()
	id, ok := b.srv.registry.UserID(addr)
	if !ok {
		t.Fatal("no user id")
	}
	return filepath.Join(b.dir, "sync", id+".json")
}

// checkComplete verifies the restarted bridge shows everything exactly once with the
// UIDs the client saw before.
func checkComplete(t *testing.T, b *bridge, seen mailboxView) {
	t.Helper()
	cl := b.imap("alex@example.com", "pw")
	inbox := view(t, cl, "INBOX", false)
	archive := view(t, cl, "Archive", false)
	if len(inbox.uids) != recoveryInbox || len(archive.uids) != recoveryArchive || len(inbox.dups)+len(archive.dups) != 0 {
		t.Fatalf("after resume: inbox %d (dups %v), archive %d (dups %v)", len(inbox.uids), inbox.dups, len(archive.uids), archive.dups)
	}
	if seen.uidValidity != 0 && inbox.uidValidity != seen.uidValidity {
		t.Fatalf("UIDVALIDITY changed: %d -> %d", seen.uidValidity, inbox.uidValidity)
	}
	for id, uid := range seen.byMsgID {
		if inbox.byMsgID[id] != uid {
			t.Errorf("%s: UID %d before the interruption, %d after", id, uid, inbox.byMsgID[id])
		}
	}
	if n := b.f.EmailCount(); n != recoveryTotal {
		t.Fatalf("Mailflare changed: %d emails", n)
	}
}

// Interrupted while downloading a later batch: the batches already stored are kept and
// never downloaded again; only the interrupted batch is fetched twice.
func TestInitialSyncInterruptedDuringDownload(t *testing.T) {
	f, ids := seedRecovery(t)
	dir := t.TempDir()
	b := startBridge(t, f, dir, "alex@example.com")
	gate := mailflaretest.NewGate()
	f.Inject(mailflaretest.Fault{Op: "download", Nth: 2*createBatch + 1, Gate: gate}) // first download of batch 3
	startSync(b, "alex@example.com", "pw")
	recv(t, "batch 3", gate.Reached())

	// A client already sees the first two batches; remember their UIDs.
	cl := b.imap("alex@example.com", "pw")
	seen := view(t, cl, "INBOX", false)
	if len(seen.uids) != 2*createBatch || len(seen.dups) != 0 {
		t.Fatalf("before the interruption: %d messages, dups %v", len(seen.uids), seen.dups)
	}
	b.stop() // "crash" mid-batch: the held download is abandoned
	f.ClearFaults()

	b = startBridge(t, f, dir, "alex@example.com")
	b.login("alex@example.com", "pw")
	checkComplete(t, b, seen)
	stored := 0
	for _, id := range ids {
		switch n := f.DownloadCount(id); {
		case n == 1:
			stored++
		case n > 2:
			t.Errorf("%s downloaded %d times", id, n)
		}
	}
	if total := f.DownloadCount(); total > recoveryTotal+createBatch {
		t.Fatalf("%d downloads for %d messages: the stored batches were downloaded again", total, recoveryTotal)
	}
	if stored < recoveryTotal-createBatch {
		t.Fatalf("only %d messages downloaded once", stored)
	}
}

// Interrupted after gluon stored batches whose checkpoint never reached the disk (the
// sync state is older than gluon): the replay must not duplicate messages or change UIDs.
func TestInitialSyncGluonAheadOfCheckpoint(t *testing.T) {
	f, _ := seedRecovery(t)
	dir := t.TempDir()
	b := startBridge(t, f, dir, "alex@example.com")
	g1, g2 := mailflaretest.NewGate(), mailflaretest.NewGate()
	f.Inject(mailflaretest.Fault{Op: "download", Nth: createBatch + 1, Gate: g1})   // batch 1 checkpointed
	f.Inject(mailflaretest.Fault{Op: "download", Nth: 3*createBatch + 1, Gate: g2}) // batches 1-3 checkpointed
	startSync(b, "alex@example.com", "pw")
	recv(t, "batch 2", g1.Reached())
	path := statePathOf(t, b, "alex@example.com")
	old, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("no checkpoint after batch 1: %v", err)
	}
	g1.Release()
	recv(t, "batch 4", g2.Reached())
	cl := b.imap("alex@example.com", "pw")
	seen := view(t, cl, "INBOX", false)
	if len(seen.uids) != 3*createBatch {
		t.Fatalf("before the interruption: %d messages", len(seen.uids))
	}
	b.stop()
	f.ClearFaults()
	if err := os.WriteFile(path, old, 0o600); err != nil { // the later checkpoints were "lost"
		t.Fatal(err)
	}

	b = startBridge(t, f, dir, "alex@example.com")
	b.login("alex@example.com", "pw")
	checkComplete(t, b, seen)
}

// Interrupted while listing (between Email/query pages, before anything was created).
func TestInitialSyncInterruptedDuringListing(t *testing.T) {
	f, _ := seedRecovery(t)
	dir := t.TempDir()
	b := startBridge(t, f, dir, "alex@example.com")
	gate := mailflaretest.NewGate()
	f.Inject(mailflaretest.Fault{Op: "Email/query", Nth: 2, Gate: gate})
	startSync(b, "alex@example.com", "pw")
	recv(t, "page 2", gate.Reached())
	b.stop()
	f.ClearFaults()
	if f.DownloadCount() != 0 {
		t.Fatal("downloads before the listing finished")
	}

	b = startBridge(t, f, dir, "alex@example.com")
	b.login("alex@example.com", "pw")
	checkComplete(t, b, mailboxView{})
	if n := f.DownloadCount(); n != recoveryTotal {
		t.Fatalf("%d downloads, want %d", n, recoveryTotal)
	}
}

// The checkpoint can't be written (disk full, read-only volume): the sync must not claim
// success, and once the disk is back it completes without duplicates.
func TestInitialSyncCheckpointWriteFails(t *testing.T) {
	f, _ := seedRecovery(t)
	dir := t.TempDir()
	b := startBridge(t, f, dir, "alex@example.com")
	path := statePathOf(t, b, "alex@example.com")
	gate := mailflaretest.NewGate()
	f.Inject(mailflaretest.Fault{Op: "Email/query", Gate: gate})
	c := b.conn("alex@example.com")
	synced := c.Synced()
	startSync(b, "alex@example.com", "pw")
	recv(t, "listing", gate.Reached()) // the state was loaded; now the disk goes bad
	// Make the state file's directory unusable (works as root too): a file where the
	// directory should be.
	syncDir := filepath.Dir(path)
	if err := os.RemoveAll(syncDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(syncDir, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	gate.Release()
	waitFor(t, "a failed attempt", func() bool { return f.DownloadCount() >= createBatch })
	select {
	case <-synced:
		t.Fatal("sync reported success although nothing could be saved")
	default:
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("state file exists")
	}
	c.eng.mu.Lock()
	advanced := c.eng.st.EmailState != ""
	c.eng.mu.Unlock()
	if advanced {
		t.Fatal("the sync state advanced although its checkpoint failed")
	}
	b.stop()

	os.Remove(syncDir)
	os.MkdirAll(syncDir, 0o700)
	b = startBridge(t, f, dir, "alex@example.com")
	b.login("alex@example.com", "pw")
	checkComplete(t, b, mailboxView{})
}
