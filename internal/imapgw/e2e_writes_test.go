package imapgw

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

// writeEnv is a running bridge (real gluon + connector) over a fake Mailflare with
// one address, logged in and synced, plus an IMAP client.
type writeEnv struct {
	t    *testing.T
	f    *mailflaretest.Server
	srv  *Server
	conn *Connector
	cl   *imapclient.Client
	ids  []string // Mailflare ids of the 3 inbox messages
}

func newWriteEnv(t *testing.T) *writeEnv {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	const addr, pass = "alex@example.com", "pw"
	f := mailflaretest.New(pass, "Alex <alex@example.com>")
	t.Cleanup(f.Close)
	e := &writeEnv{t: t, f: f}
	for i := range 3 {
		e.ids = append(e.ids, f.Deliver("1-inbox", fmt.Appendf(nil,
			"From: a@example.org\r\nTo: alex@example.com\r\nSubject: hello %d\r\nMessage-ID: <m%d@example.org>\r\nDate: Mon, 1 Jun 2026 10:00:00 +0000\r\n\r\nbody %d\r\n", i, i, i)))
	}
	srv, err := NewServer(ServerOptions{DataDir: t.TempDir(), MailflareURL: f.URL, HTTP: f.Client(), PollInterval: time.Hour, Log: slog.Default()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close(context.Background()) })
	if err := srv.SetAccounts(ctx, []string{addr}); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	srv.Serve(ctx, l)
	e.srv = srv
	e.conn, _ = srv.Connector(addr)
	nc, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	e.cl = imapclient.New(nc, nil)
	t.Cleanup(func() { e.cl.Close() })
	synced := e.conn.Synced()
	if err := e.cl.Login(addr, pass).Wait(); err != nil {
		t.Fatal(err)
	}
	// The very first LIST after the first login must already show the folders (isync
	// lists once and gives up on an empty answer): Authorize waits for the first sync.
	if list, err := e.cl.List("", "*", nil).Collect(); err != nil || len(list) < 6 {
		t.Fatalf("first LIST after login: %d folders, %v", len(list), err)
	}
	<-synced
	return e
}

// poll runs one sync pass and waits for it.
func (e *writeEnv) poll() {
	e.t.Helper()
	synced := e.conn.Synced()
	e.conn.PollNow()
	select {
	case <-synced:
	case <-time.After(10 * time.Second):
		e.t.Fatal("poll did not finish")
	}
}

func (e *writeEnv) uid(msgID string) imap.UID {
	e.t.Helper()
	res, err := e.cl.UIDSearch(&imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: msgID}}}, nil).Wait()
	if err != nil || len(res.AllUIDs()) != 1 {
		e.t.Fatalf("UID of %s: %v %v", msgID, res, err)
	}
	return res.AllUIDs()[0]
}

func (e *writeEnv) count(mailbox string) int {
	e.t.Helper()
	sel, err := e.cl.Select(mailbox, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		e.t.Fatalf("select %s: %v", mailbox, err)
	}
	return int(sel.NumMessages)
}

func TestMoveAndExpunge(t *testing.T) {
	e := newWriteEnv(t)
	e.count("INBOX")

	// MOVE to Archive: Mailflare moves the same email; a poll doesn't undo or duplicate it.
	if _, err := e.cl.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cl.Move(imap.UIDSetNum(e.uid("m0@example.org")), "Archive").Wait(); err != nil {
		t.Fatalf("MOVE: %v", err)
	}
	if m, _ := e.f.Email(e.ids[0]); m.Mailbox != "1-archive" {
		t.Fatalf("Mailflare has it in %s", m.Mailbox)
	}
	e.poll()
	if e.count("INBOX") != 2 || e.count("Archive") != 1 {
		t.Fatalf("after poll: inbox %d, archive %d", e.count("INBOX"), e.count("Archive"))
	}

	// Delete from the Inbox the IMAP way (\Deleted + EXPUNGE): into Trash, and the
	// next poll shows it there.
	if _, err := e.cl.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	uid := e.uid("m1@example.org")
	if err := e.cl.Store(imap.UIDSetNum(uid), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close(); err != nil {
		t.Fatal(err)
	}
	if err := e.cl.UIDExpunge(imap.UIDSetNum(uid)).Close(); err != nil {
		t.Fatalf("EXPUNGE: %v", err)
	}
	if m, ok := e.f.Email(e.ids[1]); !ok || m.Mailbox != "1-trash" {
		t.Fatalf("deleted mail: %+v %v", m, ok)
	}
	e.poll()
	if e.count("INBOX") != 1 || e.count("Trash") != 1 {
		t.Fatalf("after delete: inbox %d, trash %d", e.count("INBOX"), e.count("Trash"))
	}

	// Delete from Trash: gone for good.
	if _, err := e.cl.Select("Trash", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	uid = e.uid("m1@example.org")
	if err := e.cl.Store(imap.UIDSetNum(uid), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close(); err != nil {
		t.Fatal(err)
	}
	if err := e.cl.UIDExpunge(imap.UIDSetNum(uid)).Close(); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.f.Email(e.ids[1]); ok {
		t.Fatal("still in Mailflare after deleting from Trash")
	}
	e.poll()
	if e.count("Trash") != 0 {
		t.Fatal("still in Trash")
	}

	// Mailflare refuses: the client gets NO and nothing moves.
	if _, err := e.cl.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cl.Move(imap.UIDSetNum(e.uid("m2@example.org")), "Sent").Wait(); err == nil {
		t.Fatal("MOVE into Sent accepted")
	}
	if m, _ := e.f.Email(e.ids[2]); m.Mailbox != "1-inbox" {
		t.Fatal("refused MOVE changed Mailflare")
	}
}

func TestFolders(t *testing.T) {
	e := newWriteEnv(t)
	folderNames := func() map[string]string {
		var out = map[string]string{}
		for _, m := range e.f.Mailboxes() {
			if m.ParentID != "" {
				out[m.ID] = m.Name
			}
		}
		return out
	}

	if err := e.cl.Create("Receipts", nil).Wait(); err != nil {
		t.Fatalf("CREATE: %v", err)
	}
	var id string
	for k, v := range folderNames() {
		if v == "Receipts" {
			id = k
		}
	}
	if id == "" {
		t.Fatal("folder not created in Mailflare")
	}
	for _, bad := range []string{"INBOX", "sent", "Archive", "Receipts", "A/B", "Trash"} {
		if err := e.cl.Create(bad, nil).Wait(); err == nil {
			t.Errorf("CREATE %q accepted", bad)
		}
	}

	// A message moved in makes the folder non-empty: DELETE is refused until it leaves.
	if _, err := e.cl.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cl.Move(imap.UIDSetNum(e.uid("m0@example.org")), "Receipts").Wait(); err != nil {
		t.Fatal(err)
	}
	if err := e.cl.Rename("Receipts", "Bills", nil).Wait(); err != nil {
		t.Fatalf("RENAME: %v", err)
	}
	if got := folderNames()[id]; got != "Bills" {
		t.Fatalf("Mailflare folder is %q after RENAME", got)
	}
	if err := e.cl.Rename("Bills", "Trash", nil).Wait(); err == nil {
		t.Error("RENAME to a system name accepted")
	}
	if err := e.cl.Rename("Archive", "Old", nil).Wait(); err == nil {
		t.Error("RENAME of a system folder accepted")
	}
	if err := e.cl.Delete("Bills").Wait(); err == nil {
		t.Fatal("DELETE of a non-empty folder accepted")
	}
	e.poll() // refused commands must leave the sync consistent
	if e.count("Bills") != 1 {
		t.Fatal("message missing from the folder")
	}
	if _, err := e.cl.Select("Bills", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cl.Move(imap.UIDSetNum(e.uid("m0@example.org")), "INBOX").Wait(); err != nil {
		t.Fatal(err)
	}
	if err := e.cl.Unselect().Wait(); err != nil { // gluon drops the session if the selected folder is deleted
		t.Fatal(err)
	}
	if err := e.cl.Delete("Bills").Wait(); err != nil {
		t.Fatalf("DELETE of an empty folder: %v", err)
	}
	if _, ok := folderNames()[id]; ok {
		t.Fatal("folder still in Mailflare")
	}
	if err := e.cl.Delete("Archive").Wait(); err == nil {
		t.Error("DELETE of a system folder accepted")
	}
	e.poll()
	list, err := e.cl.List("", "*", nil).Collect()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range list {
		if m.Mailbox == "Bills" || m.Mailbox == "Receipts" {
			t.Errorf("stale folder %s listed", m.Mailbox)
		}
	}
}

func (e *writeEnv) append(mailbox string, raw []byte, flags ...imap.Flag) (*imap.AppendData, error) {
	e.t.Helper()
	cmd := e.cl.Append(mailbox, int64(len(raw)), &imap.AppendOptions{Flags: flags})
	if _, err := cmd.Write(raw); err != nil {
		return nil, err
	}
	if err := cmd.Close(); err != nil {
		return nil, err
	}
	return cmd.Wait()
}

func TestAppendDrafts(t *testing.T) {
	e := newWriteEnv(t)
	draft := func(n int) []byte {
		return fmt.Appendf(nil, "From: alex@example.com\r\nTo: a@example.org\r\nSubject: draft v%d\r\nMessage-ID: <d%d@example.com>\r\nDate: Mon, 1 Jun 2026 10:00:00 +0000\r\n\r\nwork in progress %d\r\n", n, n, n)
	}
	draftIDs := func() []string {
		var out []string
		for _, id := range e.f.EmailIDs("1-drafts") {
			out = append(out, id)
		}
		return out
	}

	// Saving a draft imports it, bytes unchanged, flagged \Draft.
	if _, err := e.append("Drafts", draft(1), imap.FlagSeen, imap.FlagDraft); err != nil {
		t.Fatalf("APPEND to Drafts: %v", err)
	}
	ids := draftIDs()
	if len(ids) != 1 {
		t.Fatalf("Mailflare has %d drafts", len(ids))
	}
	if m, _ := e.f.Email(ids[0]); !bytes.Equal(m.Raw, draft(1)) || !m.Seen {
		t.Fatalf("stored draft: %+v", m)
	}
	e.poll() // the poll must not create a second copy or echo flags
	if e.count("Drafts") != 1 {
		t.Fatalf("Drafts has %d messages after the poll", e.count("Drafts"))
	}

	// Editing: append v2, then delete v1 (permanent from Drafts).
	if _, err := e.append("Drafts", draft(2), imap.FlagSeen, imap.FlagDraft); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cl.Select("Drafts", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	old := e.uid("d1@example.com")
	if err := e.cl.Store(imap.UIDSetNum(old), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close(); err != nil {
		t.Fatal(err)
	}
	if err := e.cl.UIDExpunge(imap.UIDSetNum(old)).Close(); err != nil {
		t.Fatal(err)
	}
	e.poll()
	if got := draftIDs(); len(got) != 1 {
		t.Fatalf("Mailflare has %d drafts after the edit", len(got))
	}
	if e.count("Drafts") != 1 || e.count("Trash") != 0 {
		t.Fatalf("drafts %d, trash %d", e.count("Drafts"), e.count("Trash"))
	}

	// Everything else is refused and nothing reaches Mailflare.
	before := len(e.f.EmailIDs("1-inbox"))
	for _, box := range []string{"INBOX", "Sent", "Archive", "Trash"} {
		if _, err := e.append(box, draft(9), imap.FlagSeen); err == nil {
			t.Errorf("APPEND to %s accepted", box)
		}
	}
	if len(e.f.EmailIDs("1-inbox")) != before || len(e.f.EmailIDs("1-sent")) != 0 {
		t.Fatal("a refused APPEND reached Mailflare")
	}
	// Too big for Mailflare's upload limit.
	if _, err := e.append("Drafts", append(draft(3), make([]byte, maxUpload)...), imap.FlagSeen); err == nil {
		t.Error("11 MiB draft accepted")
	}
}

// Some mail apps delete with COPY to Trash, then \Deleted + EXPUNGE on the original.
// The copy is a move in Mailflare; the expunge finds the message already in Trash.
func TestDeleteByCopyToTrash(t *testing.T) {
	e := newWriteEnv(t)
	if _, err := e.cl.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	uid := e.uid("m0@example.org")
	if _, err := e.cl.Copy(imap.UIDSetNum(uid), "Trash").Wait(); err != nil {
		t.Fatalf("COPY to Trash: %v", err)
	}
	if m, _ := e.f.Email(e.ids[0]); m.Mailbox != "1-trash" {
		t.Fatalf("Mailflare has it in %s", m.Mailbox)
	}
	if err := e.cl.Store(imap.UIDSetNum(uid), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close(); err != nil {
		t.Fatal(err)
	}
	if err := e.cl.UIDExpunge(imap.UIDSetNum(uid)).Close(); err != nil {
		t.Fatalf("EXPUNGE: %v", err)
	}
	if m, ok := e.f.Email(e.ids[0]); !ok || m.Mailbox != "1-trash" {
		t.Fatalf("after expunge: %+v %v (must still be in Trash, not destroyed)", m, ok)
	}
	e.poll()
	if e.count("INBOX") != 2 || e.count("Trash") != 1 {
		t.Fatalf("after poll: inbox %d, trash %d", e.count("INBOX"), e.count("Trash"))
	}

	// COPY into any other folder files the message there the same way; Sent and
	// Drafts stay refused.
	if _, err := e.cl.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cl.Copy(imap.UIDSetNum(e.uid("m1@example.org")), "Sent").Wait(); err == nil {
		t.Fatal("COPY to Sent accepted")
	}
	if m, _ := e.f.Email(e.ids[1]); m.Mailbox != "1-inbox" {
		t.Fatal("refused COPY changed Mailflare")
	}
	uid = e.uid("m1@example.org")
	if _, err := e.cl.Copy(imap.UIDSetNum(uid), "Archive").Wait(); err != nil {
		t.Fatalf("COPY to Archive: %v", err)
	}
	if err := e.cl.Store(imap.UIDSetNum(uid), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close(); err != nil {
		t.Fatal(err)
	}
	if err := e.cl.UIDExpunge(imap.UIDSetNum(uid)).Close(); err != nil {
		t.Fatal(err)
	}
	e.poll()
	if m, _ := e.f.Email(e.ids[1]); m.Mailbox != "1-archive" || e.count("INBOX") != 1 || e.count("Archive") != 1 {
		t.Fatalf("archive by COPY: %s inbox %d archive %d", m.Mailbox, e.count("INBOX"), e.count("Archive"))
	}
}
