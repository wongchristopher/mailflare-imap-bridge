package imapgw

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ProtonMail/gluon/imap"

	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

// fakeGluon applies a connector's updates to a small model, standing in for gluon.
type fakeGluon struct {
	mu      sync.Mutex
	folders map[string]string   // mailbox id -> IMAP name
	msgs    map[string]string   // message id -> mailbox id
	flags   map[string][]string // message id -> sorted flags
	creates int
	flagUps int
	lits    map[string][]byte // message id -> literal it was created with
}

func runFakeGluon(ctx context.Context, c *Connector) *fakeGluon {
	g := &fakeGluon{folders: map[string]string{}, msgs: map[string]string{}, flags: map[string][]string{}, lits: map[string][]byte{}}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case u := <-c.GetUpdates():
				g.apply(u)
				u.Done(nil)
			}
		}
	}()
	return g
}

func sortedFlags(fs imap.FlagSet) []string {
	out := fs.ToSlice()
	slices.Sort(out)
	return out
}

func (g *fakeGluon) apply(u imap.Update) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch u := u.(type) {
	case *imap.MailboxUpdatedOrCreated:
		g.folders[string(u.Mailbox.ID)] = strings.Join(u.Mailbox.Name, "/")
	case *imap.MailboxDeleted:
		delete(g.folders, string(u.MailboxID))
	case *imap.MessagesCreated:
		for _, m := range u.Messages {
			g.creates++
			if g.lits != nil {
				g.lits[string(m.Message.ID)] = m.Literal
			}
			g.msgs[string(m.Message.ID)] = string(m.MailboxIDs[0])
			g.flags[string(m.Message.ID)] = sortedFlags(m.Message.Flags)
		}
	case *imap.MessageMailboxesUpdated:
		g.msgs[string(u.MessageID)] = string(u.MailboxIDs[0])
		g.flags[string(u.MessageID)] = sortedFlags(u.Flags)
	case *imap.MessageFlagsUpdated:
		g.flagUps++
		g.flags[string(u.MessageID)] = sortedFlags(u.Flags)
	case *imap.MessageDeleted:
		delete(g.msgs, string(u.MessageID))
	default:
		panic(fmt.Sprintf("unexpected update %T", u))
	}
}

func (g *fakeGluon) snapshot() (map[string]string, map[string]string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f, m := map[string]string{}, map[string]string{}
	for k, v := range g.folders {
		f[k] = v
	}
	for k, v := range g.msgs {
		m[k] = v
	}
	return f, m
}

func waitSynced(t *testing.T, c *Connector) {
	t.Helper()
	select {
	case <-c.Synced():
	case <-time.After(10 * time.Second):
		t.Fatal("no sync within 10 s")
	}
}

func TestSync(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := mailflaretest.New("pw", "Alex <alex@example.com>", "Other <other@example.com>")
	defer f.Close()
	f.AddFolder("u-arch", "Archive", "1")
	var inbox []string
	for i := range 120 {
		inbox = append(inbox, f.Deliver("1-inbox", fmt.Appendf(nil, "Subject: m%d\r\n\r\nbody\r\n", i)))
	}
	other := f.Deliver("2-inbox", []byte("Subject: not ours\r\n\r\nx\r\n"))
	f.SetFlags(inbox[0], true, true)

	state := t.TempDir() + "/state.json"
	c := New("alex@example.com", Options{MailflareURL: f.URL, HTTP: f.Client(), PollInterval: time.Hour, StatePath: state})
	g := runFakeGluon(ctx, c)
	go c.Run(ctx)

	// Nothing happens before a login.
	time.Sleep(50 * time.Millisecond)
	if f.CallCount("Email/get") != 0 {
		t.Fatal("synced before any login")
	}
	synced := c.Synced()
	if !c.Authorize(ctx, "alex@example.com", []byte("pw")) {
		t.Fatal("login refused")
	}
	<-synced

	folders, msgs := g.snapshot()
	if folders["u-arch"] != "u.Archive" || folders["1-archive"] != "Archive" || folders["1-junk"] != "Junk" || len(folders) != 7 {
		t.Fatalf("folders %v", folders)
	}
	if len(msgs) != 120 || msgs[other] != "" {
		t.Fatalf("got %d messages (other address's: %q)", len(msgs), msgs[other])
	}
	if got := g.flags[inbox[0]]; !slices.Equal(got, []string{`\Flagged`, `\Seen`}) {
		t.Fatalf("flags %v", got)
	}

	// Web-UI changes: move, star, delete, new mail, folder rename and a new folder.
	f.Move(inbox[1], "1-archive")
	f.SetFlags(inbox[2], false, true)
	f.Destroy(inbox[3])
	newID := f.Deliver("1-inbox", []byte("Subject: new\r\n\r\nx\r\n"))
	f.RenameFolder("u-arch", "Old stuff")
	f.AddFolder("u-new", "Receipts", "1")
	f.Move(inbox[4], "u-new")
	flagUps := g.flagUps
	synced = c.Synced()
	c.PollNow()
	<-synced

	folders, msgs = g.snapshot()
	if msgs[inbox[1]] != "1-archive" || msgs[inbox[3]] != "" || msgs[newID] != "1-inbox" || msgs[inbox[4]] != "u-new" {
		t.Fatalf("after poll: %v %v %v %v", msgs[inbox[1]], msgs[inbox[3]], msgs[newID], msgs[inbox[4]])
	}
	if folders["u-arch"] != "Old stuff" || folders["u-new"] != "Receipts" {
		t.Fatalf("folders after poll %v", folders)
	}
	if g.flagUps != flagUps+1 {
		t.Fatalf("flag updates: %d, want exactly 1 (the star)", g.flagUps-flagUps)
	}

	// A flag the client set is not echoed back to gluon as a remote change.
	if err := c.MarkMessagesSeen(ctx, nil, []imap.MessageID{imap.MessageID(inbox[5])}, true); err != nil {
		t.Fatal(err)
	}
	flagUps = g.flagUps
	synced = c.Synced()
	c.PollNow()
	<-synced
	if g.flagUps != flagUps {
		t.Fatal("client's own \\Seen echoed back as a remote flag update")
	}

	// Restart: state is reloaded, nothing is created again.
	cancel()
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	creates := g.creates
	c2 := New("alex@example.com", Options{MailflareURL: f.URL, HTTP: f.Client(), PollInterval: time.Hour, StatePath: state})
	g.mu.Lock()
	g2 := &fakeGluon{folders: g.folders, msgs: g.msgs, flags: g.flags, creates: g.creates}
	g.mu.Unlock()
	go func() {
		for {
			select {
			case <-ctx2.Done():
				return
			case u := <-c2.GetUpdates():
				g2.apply(u)
				u.Done(nil)
			}
		}
	}()
	go c2.Run(ctx2)
	synced = c2.Synced()
	c2.Authorize(ctx2, "alex@example.com", []byte("pw"))
	<-synced
	if g2.creates != creates {
		t.Fatalf("restart re-created %d messages", g2.creates-creates)
	}

	// Change log pruned: a full diff resync, no duplicates, deletions noticed.
	f.Destroy(inbox[6])
	f.Prune()
	synced = c2.Synced()
	c2.PollNow()
	<-synced // the failed poll resets the state ...
	synced = c2.Synced()
	c2.PollNow()
	waitSynced(t, c2) // ... and the full resync follows
	_, msgs = g2.snapshot()
	if msgs[inbox[6]] != "" || len(msgs) != 119 || g2.creates != creates {
		t.Fatalf("after resync: %d messages, deleted one present: %v, re-created %d", len(msgs), msgs[inbox[6]] != "", g2.creates-creates)
	}
	_ = synced
}

func TestSyncRevokedPassword(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	defer f.Close()
	c := New("alex@example.com", Options{MailflareURL: f.URL, HTTP: f.Client(), PollInterval: time.Hour, StatePath: t.TempDir() + "/s.json"})
	runFakeGluon(ctx, c)
	go c.Run(ctx)
	synced := c.Synced()
	c.Authorize(ctx, "alex@example.com", []byte("pw"))
	<-synced

	f.Password = "new"
	c.PollNow()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := c.Store(); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("revoked password still in use")
		}
		time.Sleep(10 * time.Millisecond)
	}
	synced = c.Synced()
	if !c.Authorize(ctx, "alex@example.com", []byte("new")) {
		t.Fatal("new password refused")
	}
	waitSynced(t, c)
	_ = synced
}
