package mailflare_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"mailflare-imap-bridge/internal/jmap"
	"mailflare-imap-bridge/internal/mailflare"
	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

func open(t *testing.T, f *mailflaretest.Server, addr, pass string) (*mailflare.Store, error) {
	t.Helper()
	c := jmap.New(f.URL, addr, pass)
	c.HTTP = f.Client()
	return mailflare.Open(context.Background(), c, addr)
}

func TestOpen(t *testing.T) {
	f := mailflaretest.New("pw", "Alex <alex@example.com>", "Other <other@example.com>")
	defer f.Close()

	if _, err := open(t, f, "alex@example.com", "wrong"); !errors.Is(err, jmap.ErrUnauthorized) {
		t.Fatalf("wrong password: %v", err)
	}
	if _, err := open(t, f, "nobody@example.com", "pw"); !errors.Is(err, mailflare.ErrAddressMismatch) {
		t.Fatalf("other address: %v", err)
	}
	s, err := open(t, f, "Alex@Example.com", "pw")
	if err != nil {
		t.Fatal(err)
	}
	if s.Address() != "alex@example.com" {
		t.Fatalf("address %q", s.Address())
	}
	folders, _, err := s.Folders(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range folders {
		ids = append(ids, m.ID)
	}
	if !slices.Equal(ids, []string{"1-inbox", "1-drafts", "1-sent", "1-archive", "1-junk", "1-trash"}) {
		t.Fatalf("folders %v", ids)
	}
}

func TestListGetDownloadChanges(t *testing.T) {
	ctx := context.Background()
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	defer f.Close()
	var want []string
	for i := range 450 {
		want = append(want, f.Deliver("1-inbox", fmt.Appendf(nil, "Subject: %d\r\n\r\nbody\r\n", i)))
	}
	s, err := open(t, f, "alex@example.com", "pw")
	if err != nil {
		t.Fatal(err)
	}
	ids, err := s.ListFolder(ctx, "1-inbox")
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 450 || ids[0] != want[449] {
		t.Fatalf("listed %d, first %s", len(ids), ids[0])
	}
	emails, state, err := s.GetEmails(ctx, append(ids, "gone"))
	if err != nil {
		t.Fatal(err)
	}
	if len(emails) != 450 || state == "" {
		t.Fatalf("got %d emails, state %q", len(emails), state)
	}
	raw, err := s.Download(ctx, emails[0].BlobID)
	if err != nil || len(raw) == 0 {
		t.Fatalf("download: %d bytes, %v", len(raw), err)
	}
	_, mstate, _ := s.Folders(ctx)

	f.Move(want[0], "1-archive")
	f.SetFlags(want[1], true, false)
	f.Destroy(want[2])
	newID := f.Deliver("1-inbox", []byte("Subject: new\r\n\r\nx\r\n"))
	ch, err := s.Changes(ctx, state, mstate)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ch.Email.Created, []string{newID}) || !slices.Equal(ch.Email.Updated, []string{want[0], want[1]}) ||
		!slices.Equal(ch.Email.Destroyed, []string{want[2]}) || !ch.MailboxChanged {
		t.Fatalf("changes %+v", ch)
	}

	if err := s.SetKeyword(ctx, []string{want[3]}, "$flagged", true); err != nil {
		t.Fatal(err)
	}
	if e, _ := f.Email(want[3]); !e.Flagged {
		t.Fatal("flag not set")
	}
	if err := s.SetKeyword(ctx, []string{want[3]}, "$flagged", false); err != nil {
		t.Fatal(err)
	}
	if e, _ := f.Email(want[3]); e.Flagged {
		t.Fatal("flag not cleared")
	}
	if err := s.SetKeyword(ctx, []string{want[2]}, "$seen", true); err == nil {
		t.Fatal("no error for a destroyed email")
	}

	f.Prune()
	if _, err := s.Changes(ctx, state, mstate); !errors.Is(err, mailflare.ErrCannotCalculateChanges) {
		t.Fatalf("after prune: %v", err)
	}
}

func TestWrites(t *testing.T) {
	ctx := context.Background()
	f := mailflaretest.New("pw", "Alex <alex@example.com>", "Other <other@example.com>")
	defer f.Close()
	a := f.Deliver("1-inbox", []byte("Subject: a\r\n\r\nx\r\n"))
	b := f.Deliver("1-inbox", []byte("Subject: b\r\n\r\nx\r\n"))
	other := f.Deliver("2-inbox", []byte("Subject: o\r\n\r\nx\r\n"))
	s, err := open(t, f, "alex@example.com", "pw")
	if err != nil {
		t.Fatal(err)
	}

	// Folders: create, duplicate, rename, system untouched, delete (empty only).
	id, err := s.CreateFolder(ctx, "Receipts")
	if err != nil || id == "" {
		t.Fatalf("create: %q %v", id, err)
	}
	if _, err := s.CreateFolder(ctx, "Receipts"); err == nil {
		t.Fatal("duplicate folder accepted")
	}
	// Mailflare's unique index (mailbox_id, name) compares exactly: a case variant is a
	// different folder (the IMAP side refuses to create one, imapgw.nameTaken).
	if _, err := s.CreateFolder(ctx, "receipts"); err != nil {
		t.Fatalf("case variant: %v", err)
	}
	if _, err := s.CreateFolder(ctx, strings.Repeat("x", 81)); err == nil {
		t.Fatal("81-char name accepted")
	}
	if err := s.RenameFolder(ctx, id, "Bills"); err != nil {
		t.Fatal(err)
	}
	if err := s.RenameFolder(ctx, "1-inbox", "Nope"); err == nil {
		t.Fatal("renamed a system mailbox")
	}

	// Moves: into a folder, not into Drafts/Sent, not across addresses.
	if err := s.MoveEmails(ctx, []string{a}, id); err != nil {
		t.Fatal(err)
	}
	if e, _ := f.Email(a); e.Mailbox != id {
		t.Fatalf("not moved: %s", e.Mailbox)
	}
	if err := s.MoveEmails(ctx, []string{b}, "1-drafts"); err == nil {
		t.Fatal("moved into Drafts")
	}
	if err := s.MoveEmails(ctx, []string{b}, "1-sent"); err == nil {
		t.Fatal("moved into Sent")
	}
	if err := s.MoveEmails(ctx, []string{other}, id); err == nil {
		t.Fatal("moved another address's mail")
	}
	if err := s.DeleteFolder(ctx, id); err == nil {
		t.Fatal("deleted a non-empty folder")
	}

	// Destroy: into Trash first, permanent from Trash.
	if err := s.DestroyEmails(ctx, []string{a}); err != nil {
		t.Fatal(err)
	}
	if e, ok := f.Email(a); !ok || e.Mailbox != "1-trash" {
		t.Fatalf("after first destroy: %+v %v", e, ok)
	}
	if err := s.DestroyEmails(ctx, []string{a}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.Email(a); ok {
		t.Fatal("still there after destroy from Trash")
	}
	if err := s.DestroyEmails(ctx, []string{a}); err == nil {
		t.Fatal("destroyed a missing email")
	}
	if err := s.DeleteFolder(ctx, id); err != nil {
		t.Fatal(err)
	}

	// Drafts: import keeps the bytes; other folders refuse.
	raw := []byte("From: alex@example.com\r\nSubject: draft\r\n\r\nhello\r\n")
	draft, err := s.ImportDraft(ctx, "1-drafts", raw, true)
	if err != nil {
		t.Fatal(err)
	}
	if e, _ := f.Email(draft); e.Mailbox != "1-drafts" || !bytes.Equal(e.Raw, raw) || !e.Seen {
		t.Fatalf("draft: %+v", e)
	}
	if _, err := s.ImportDraft(ctx, "1-inbox", raw, false); err == nil {
		t.Fatal("imported into Inbox")
	}
	if err := s.DestroyEmails(ctx, []string{draft}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.Email(draft); ok {
		t.Fatal("draft not deleted permanently")
	}
}

func TestSubmit(t *testing.T) {
	ctx := context.Background()
	f := mailflaretest.New("pw", "Alex <alex@example.com>", "Pat <pat@example.com>")
	defer f.Close()
	f.SuppressedRcpt = map[string]bool{"bounced@example.org": true}
	s, err := open(t, f, "alex@example.com", "pw")
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte("From: alex@example.com\r\nTo: pat@example.com, far@example.org\r\nBcc: hidden@example.org\r\nSubject: hi\r\nMessage-ID: <c1@client>\r\n\r\nhello\r\n")
	sentID, err := s.Submit(ctx, "1-drafts", raw)
	if err != nil {
		t.Fatal(err)
	}
	subs := f.Submissions()
	if len(subs) != 1 || subs[0].SentID != sentID || subs[0].From != "alex@example.com" ||
		!slices.Equal(subs[0].To, []string{"pat@example.com", "far@example.org"}) || !slices.Equal(subs[0].Bcc, []string{"hidden@example.org"}) {
		t.Fatalf("submission %+v", subs)
	}
	if e, _ := f.Email(sentID); e.Mailbox != "1-sent" || bytes.Equal(e.Raw, raw) {
		t.Fatal("Sent copy should be Mailflare's rebuild in Sent")
	}
	if len(f.EmailIDs("1-drafts")) != 0 {
		t.Fatal("draft left behind after sending")
	}
	if len(f.EmailIDs("2-inbox")) != 1 {
		t.Fatal("local recipient got nothing")
	}

	// Refused: the draft is cleaned up and the error says why.
	_, err = s.Submit(ctx, "1-drafts", []byte("From: alex@example.com\r\nTo: bounced@example.org\r\nSubject: x\r\n\r\nx\r\n"))
	var se *mailflare.SubmitError
	if !errors.As(err, &se) || se.Kind != mailflare.SubmitRefused {
		t.Fatalf("suppressed recipient: %v", err)
	}
	if len(f.EmailIDs("1-drafts")) != 0 || len(f.Submissions()) != 1 {
		t.Fatal("refused send left a draft or a submission")
	}
	// Importing outside Drafts is refused by Mailflare: not a transient error.
	if _, err := s.Submit(ctx, "1-inbox", raw); !errors.As(err, &se) || se.Kind != mailflare.SubmitRefused {
		t.Fatalf("bad drafts folder: %v", err)
	}
	// Outage: a transport error, not a SubmitError.
	f.FailNext = 1
	if _, err := s.Submit(ctx, "1-drafts", raw); err == nil || errors.As(err, &se) {
		t.Fatalf("outage: %v", err)
	}
}

// Download reads at most MaxDownload bytes: a larger message is an error, not a buffer
// as big as the server cares to send.
func TestDownloadCapped(t *testing.T) {
	old := mailflare.MaxDownload
	mailflare.MaxDownload = 1024
	t.Cleanup(func() { mailflare.MaxDownload = old })
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	defer f.Close()
	small := f.Deliver("1-inbox", []byte("Subject: small\r\n\r\nhi\r\n"))
	exact := f.Deliver("1-inbox", append([]byte("Subject: exact\r\n\r\n"), bytes.Repeat([]byte("x"), 1024-len("Subject: exact\r\n\r\n"))...))
	big := f.Deliver("1-inbox", append([]byte("Subject: big\r\n\r\n"), bytes.Repeat([]byte("x"), 1<<20)...))
	s, err := open(t, f, "alex@example.com", "pw")
	if err != nil {
		t.Fatal(err)
	}
	emails, _, err := s.GetEmails(context.Background(), []string{small, exact, big})
	if err != nil || len(emails) != 3 {
		t.Fatalf("%d emails, %v", len(emails), err)
	}
	blob := map[string]string{}
	for _, e := range emails {
		blob[e.ID] = e.BlobID
	}
	for id, wantErr := range map[string]bool{small: false, exact: false, big: true} {
		raw, err := s.Download(context.Background(), blob[id])
		if wantErr != errors.Is(err, mailflare.ErrMessageTooLarge) || (wantErr && raw != nil) || (!wantErr && (err != nil || len(raw) == 0)) {
			t.Errorf("%s: %d bytes, %v (want error: %v)", id, len(raw), err, wantErr)
		}
	}
}
