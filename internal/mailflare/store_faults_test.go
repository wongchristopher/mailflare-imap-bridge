package mailflare_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"mailflare-imap-bridge/internal/jmap"
	"mailflare-imap-bridge/internal/mailflare"
	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

func seedInbox(f *mailflaretest.Server, n int) []string {
	var ids []string
	for i := range n {
		ids = append(ids, f.Deliver("1-inbox", fmt.Appendf(nil, "Subject: %d\r\n\r\nx\r\n", i)))
	}
	return ids
}

// listDuring lists the inbox while change runs between page 1 and page 2.
func listDuring(t *testing.T, f *mailflaretest.Server, s *mailflare.Store, change func()) ([]string, error) {
	t.Helper()
	g := mailflaretest.NewGate()
	f.Inject(mailflaretest.Fault{Op: "Email/query", Nth: 2, Gate: g})
	type res struct {
		ids []string
		err error
	}
	done := make(chan res, 1)
	go func() {
		ids, err := s.ListFolder(context.Background(), "1-inbox")
		done <- res{ids, err}
	}()
	<-g.Reached()
	change()
	g.Release()
	r := <-done
	return r.ids, r.err
}

func TestListFolderArrivalsDuringListing(t *testing.T) {
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	defer f.Close()
	ids := seedInbox(f, 450)
	s, _ := open(t, f, "alex@example.com", "pw")
	calls := f.CallCount("Email/query")
	got, err := listDuring(t, f, s, func() {
		f.Deliver("1-inbox", []byte("Subject: new 1\r\n\r\nx\r\n"))
		f.Deliver("1-inbox", []byte("Subject: new 2\r\n\r\nx\r\n"))
	})
	if err != nil {
		t.Fatal(err)
	}
	// Arrivals only repeat ids at the boundary: no restart, every old id once.
	if n := f.CallCount("Email/query") - calls; n != 3 {
		t.Errorf("%d queries, want 3 (no restart)", n)
	}
	for _, id := range ids {
		if c := countOf(got, id); c != 1 {
			t.Fatalf("%s listed %d times", id, c)
		}
	}
}

func TestListFolderRemovalsDuringListing(t *testing.T) {
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	defer f.Close()
	ids := seedInbox(f, 450) // newest first: ids[449..250] on page 1
	s, _ := open(t, f, "alex@example.com", "pw")
	got, err := listDuring(t, f, s, func() {
		f.Move(ids[400], "1-archive")
		f.Destroy(ids[300])
	})
	if err != nil {
		t.Fatal(err)
	}
	want := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == ids[400] || id == ids[300] })
	if len(got) != len(want) {
		t.Fatalf("listed %d, want %d", len(got), len(want))
	}
	for _, id := range want {
		if countOf(got, id) != 1 {
			t.Fatalf("%s missing or repeated", id)
		}
	}
}

func TestListFolderNeverSettles(t *testing.T) {
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	defer f.Close()
	ids := seedInbox(f, 450)
	s, _ := open(t, f, "alex@example.com", "pw")
	// Every second page sees one more message gone from the top.
	n := 0
	f.Inject(mailflaretest.Fault{Op: "Email/query", Times: -1, Phase: mailflaretest.AfterCommit, Mutate: func(_ string, r map[string]any) {
		n++
		if n%2 == 0 {
			f.Destroy(ids[len(ids)-n/2])
		}
	}})
	_, err := s.ListFolder(context.Background(), "1-inbox")
	if !errors.Is(err, mailflare.ErrIncomplete) {
		t.Fatalf("got %v, want ErrIncomplete", err)
	}
}

func TestListFolderTruncated(t *testing.T) {
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	defer f.Close()
	seedInbox(f, 250)
	s, _ := open(t, f, "alex@example.com", "pw")
	f.Inject(mailflaretest.Fault{Op: "Email/query", Nth: 2, Phase: mailflaretest.AfterCommit, Mutate: func(_ string, r map[string]any) {
		r["ids"] = r["ids"].([]string)[:5]
	}})
	if _, err := s.ListFolder(context.Background(), "1-inbox"); !errors.Is(err, mailflare.ErrIncomplete) {
		t.Fatalf("truncated page: %v", err)
	}
	f.Inject(mailflaretest.Fault{Op: "Email/query", Phase: mailflaretest.AfterCommit, Mutate: func(_ string, r map[string]any) { delete(r, "total") }})
	if _, err := s.ListFolder(context.Background(), "1-inbox"); !errors.Is(err, mailflare.ErrIncomplete) {
		t.Fatalf("no total: %v", err)
	}
	// Empty folder and exact multiples of the page size are complete.
	if ids, err := s.ListFolder(context.Background(), "1-trash"); err != nil || len(ids) != 0 {
		t.Fatalf("empty folder: %v %v", ids, err)
	}
	seedInbox(f, 150) // 400 = 2 full pages
	if ids, err := s.ListFolder(context.Background(), "1-inbox"); err != nil || len(ids) != 400 {
		t.Fatalf("400: %d %v", len(ids), err)
	}
}

func TestGetEmailsIncomplete(t *testing.T) {
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	defer f.Close()
	ids := seedInbox(f, 3)
	s, _ := open(t, f, "alex@example.com", "pw")
	ctx := context.Background()
	f.Destroy(ids[2])
	if got, _, err := s.GetEmails(ctx, ids); err != nil || len(got) != 2 {
		t.Fatalf("notFound is not incomplete: %d %v", len(got), err)
	}
	f.Inject(mailflaretest.Fault{Op: "Email/get", Phase: mailflaretest.AfterCommit, Mutate: func(_ string, r map[string]any) {
		r["list"] = r["list"].([]map[string]any)[:1]
	}})
	if _, _, err := s.GetEmails(ctx, ids[:2]); !errors.Is(err, mailflare.ErrIncomplete) {
		t.Fatalf("left out: %v", err)
	}
	f.Inject(mailflaretest.Fault{Op: "Email/get", Phase: mailflaretest.AfterCommit, Mutate: func(_ string, r map[string]any) {
		r["list"].([]map[string]any)[0]["mailboxIds"] = map[string]bool{}
	}})
	if _, _, err := s.GetEmails(ctx, ids[:2]); !errors.Is(err, mailflare.ErrIncomplete) {
		t.Fatalf("no mailbox: %v", err)
	}
	_, mstate, _ := s.Folders(ctx)
	state, _ := s.EmailState(ctx)
	f.Inject(mailflaretest.Fault{Op: "Email/changes", Phase: mailflaretest.AfterCommit, Mutate: func(m string, r map[string]any) {
		if m == "Email/changes" {
			r["newState"] = ""
		}
	}})
	if _, err := s.Changes(ctx, state, mstate); !errors.Is(err, mailflare.ErrIncomplete) {
		t.Fatalf("empty new state: %v", err)
	}
}

func countOf(list []string, id string) (n int) {
	for _, x := range list {
		if x == id {
			n++
		}
	}
	return
}

func TestSubmitOutcomes(t *testing.T) {
	ctx := context.Background()
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	defer f.Close()
	s, _ := open(t, f, "alex@example.com", "pw")
	raw := []byte("From: alex@example.com\r\nTo: far@example.org\r\nSubject: x\r\nMessage-ID: <x@c>\r\n\r\nhi\r\n")

	// Sent, answer lost: success without a Sent id, nothing left in Drafts.
	f.Inject(mailflaretest.Fault{Op: "EmailSubmission/set", Phase: mailflaretest.AfterCommit, Drop: true})
	if id, err := s.Submit(ctx, "1-drafts", raw); err != nil || id != "" || len(f.Submissions()) != 1 {
		t.Fatalf("lost answer: %q %v, %d submissions", id, err, len(f.Submissions()))
	}
	// Not sent: a plain error, the draft removed.
	f.Inject(mailflaretest.Fault{Op: "EmailSubmission/set", Drop: true})
	_, err := s.Submit(ctx, "1-drafts", raw)
	var unknown *mailflare.SubmitUnknownError
	if err == nil || errors.As(err, &unknown) || len(f.EmailIDs("1-drafts")) != 0 || len(f.Submissions()) != 1 {
		t.Fatalf("not sent: %v, %d drafts", err, len(f.EmailIDs("1-drafts")))
	}
	// Can't tell: SubmitUnknownError naming the draft; DraftSent answers later.
	f.Inject(mailflaretest.Fault{Op: "EmailSubmission/set", Phase: mailflaretest.AfterCommit, Drop: true})
	f.Inject(mailflaretest.Fault{Op: "Email/get", Status: 503})
	_, err = s.Submit(ctx, "1-drafts", raw)
	if !errors.As(err, &unknown) || unknown.DraftID == "" {
		t.Fatalf("unknown: %v", err)
	}
	if sent, err := s.DraftSent(ctx, unknown.DraftID, "1-drafts"); err != nil || !sent {
		t.Fatalf("DraftSent: %v %v", sent, err)
	}
	// A draft still in Drafts was not sent.
	d, _ := s.ImportDraft(ctx, "1-drafts", raw, true)
	if sent, err := s.DraftSent(ctx, d, "1-drafts"); err != nil || sent {
		t.Fatalf("DraftSent of a waiting draft: %v %v", sent, err)
	}
	// Unauthorized: the draft check is refused too, so the outcome is unknown, and the
	// error still says the password is bad.
	s.RemoveDraft(ctx, d)
	f.Inject(mailflaretest.Fault{Op: "EmailSubmission/set", Status: 401})
	if _, err := s.Submit(ctx, "1-drafts", raw); !errors.Is(err, jmap.ErrUnauthorized) {
		t.Fatalf("401: %v", err)
	}
	// Too large for the upload: a permanent SubmitTooLarge, not a retryable error.
	var se *mailflare.SubmitError
	if _, err := s.Submit(ctx, "1-drafts", make([]byte, mailflaretest.MaxUpload+1)); !errors.As(err, &se) || se.Kind != mailflare.SubmitTooLarge {
		t.Fatalf("too large: %v", err)
	}
}

// FoldersStillThere: a folder below the root is there, a deleted one isn't, another
// address's folder isn't this address's, and one left out of the answer is an error.
func TestFoldersStillThere(t *testing.T) {
	f := mailflaretest.New("pw", "Alex <alex@example.com>", "Pat <pat@example.com>")
	defer f.Close()
	f.AddFolder("1-a", "A", "1")
	f.AddFolder("1-b", "B", "1")
	f.AddFolder("2-c", "C", "2")
	f.DeleteFolder("1-b")
	s, _ := open(t, f, "alex@example.com", "pw")
	there, err := s.FoldersStillThere(context.Background(), []string{"1-a", "1-b", "2-c", "nope"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(there, []string{"1-a"}) {
		t.Fatalf("there = %v", there)
	}
	f.Inject(mailflaretest.Fault{Op: "Mailbox/get", Phase: mailflaretest.AfterCommit, Mutate: func(_ string, r map[string]any) {
		r["list"] = []map[string]any{}
		r["notFound"] = []string{}
	}})
	if _, err := s.FoldersStillThere(context.Background(), []string{"1-a"}); !errors.Is(err, mailflare.ErrIncomplete) {
		t.Fatalf("left out: %v", err)
	}
}

// More folders than Mailflare allows in one Mailbox/get (200) are checked in batches:
// asking for them all at once fails every poll and the account never converges.
func TestFoldersStillThereBatches(t *testing.T) {
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	defer f.Close()
	var ids []string
	for i := range 450 {
		id := fmt.Sprintf("1-f%d", i)
		f.AddFolder(id, fmt.Sprintf("F%d", i), "1")
		ids = append(ids, id)
	}
	f.DeleteFolder("1-f300")
	s, _ := open(t, f, "alex@example.com", "pw")
	there, err := s.FoldersStillThere(context.Background(), ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(there) != 449 || slices.Contains(there, "1-f300") {
		t.Fatalf("%d folders still there (want 449, without 1-f300)", len(there))
	}
}

// If the check after a failed submission is refused with a 401, the error says both: the
// outcome is unknown, and the password is gone (so SMTP answers 454 and the account's
// sessions end, instead of a retryable 451).
func TestSubmitUnknownKeepsUnauthorized(t *testing.T) {
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	defer f.Close()
	s, _ := open(t, f, "alex@example.com", "pw")
	raw := []byte("From: alex@example.com\r\nTo: far@example.org\r\nSubject: x\r\nMessage-ID: <x@c>\r\n\r\nhi\r\n")
	f.Inject(mailflaretest.Fault{Op: "EmailSubmission/set", Phase: mailflaretest.AfterCommit, Drop: true})
	f.Inject(mailflaretest.Fault{Op: "Email/get", Status: 401})
	_, err := s.Submit(context.Background(), "1-drafts", raw)
	var unknown *mailflare.SubmitUnknownError
	if !errors.As(err, &unknown) || !errors.Is(err, jmap.ErrUnauthorized) {
		t.Fatalf("want an unknown outcome that is also unauthorized, got %v", err)
	}
}
