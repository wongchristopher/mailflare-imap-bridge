package imapgw

import (
	"bytes"
	"net/mail"
	"slices"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

// P0: MOVE, STORE and EXPUNGE of several messages where Mailflare commits some and
// refuses (or loses the answer for) others. The client gets an error, and the next
// sync makes it see exactly what Mailflare did: nothing unrelated lost, duplicated or
// brought back, and repeating the command changes nothing more than intended.

func messageIDOfRaw(raw []byte) string {
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return ""
	}
	return m.Header.Get("Message-ID")
}

// matchesUpstream checks every folder the client sees against Mailflare: same messages
// (by Message-ID), each exactly once.
func matchesUpstream(t *testing.T, f *mailflaretest.Server, cl *imapclient.Client, root string) {
	t.Helper()
	names := map[string]string{"inbox": "INBOX", "archive": "Archive", "trash": "Trash", "drafts": "Drafts", "sent": "Sent", "junk": "Junk"}
	for role, name := range names {
		var want []string
		for _, id := range f.EmailIDs(root + "-" + role) {
			e, _ := f.Email(id)
			want = append(want, trimAngles(messageIDOfRaw(e.Raw)))
		}
		v := view(t, cl, name, false)
		var got []string
		for id := range v.byMsgID {
			got = append(got, id)
		}
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) || len(v.dups) != 0 {
			t.Errorf("%s: client sees %v (dups %v), Mailflare has %v", name, got, v.dups, want)
		}
	}
}

func trimAngles(s string) string {
	if len(s) > 1 && s[0] == '<' && s[len(s)-1] == '>' {
		return s[1 : len(s)-1]
	}
	return s
}

type partialEnv struct {
	b   *bridge
	f   *mailflaretest.Server
	cl  *imapclient.Client
	ids []string // Mailflare ids, ids[i] has Message-ID <m{i}@example.org>
}

func newPartialEnv(t *testing.T, n int) *partialEnv {
	t.Helper()
	fastBackoff(t)
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	t.Cleanup(f.Close)
	e := &partialEnv{f: f}
	for i := range n {
		e.ids = append(e.ids, f.Deliver("1-inbox", msg(i, "alex@example.com")))
	}
	e.b = startBridge(t, f, t.TempDir(), "alex@example.com")
	e.b.login("alex@example.com", "pw")
	e.cl = e.b.imap("alex@example.com", "pw")
	if _, err := e.cl.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *partialEnv) uids(t *testing.T, idx ...int) imap.UIDSet {
	t.Helper()
	v := view(t, e.cl, "INBOX", false)
	if _, err := e.cl.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	var set imap.UIDSet
	for _, i := range idx {
		u, ok := v.byMsgID[msgIDN(i)]
		if !ok {
			t.Fatalf("m%d not in INBOX", i)
		}
		set.AddNum(u)
	}
	return set
}

func msgIDN(i int) string { return "m" + itoa(i) + "@example.org" }

func itoa(i int) string {
	b := []byte{}
	for {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
		if i == 0 {
			return string(b)
		}
	}
}

func TestPartialMove(t *testing.T) {
	e := newPartialEnv(t, 8)
	e.f.Pin(e.ids[1], e.ids[3])
	before := view(t, e.cl, "INBOX", false)
	set := e.uids(t, 0, 1, 2, 3, 4)
	if _, err := e.cl.Move(set, "Archive").Wait(); err == nil {
		t.Fatal("partially refused MOVE answered OK")
	}
	e.b.poll("alex@example.com")
	matchesUpstream(t, e.f, e.cl, "1")
	if n := len(e.f.EmailIDs("1-archive")); n != 3 {
		t.Fatalf("Mailflare archive has %d", n)
	}
	// Untouched messages keep their UIDs.
	after := view(t, e.cl, "INBOX", false)
	for _, i := range []int{1, 3, 5, 6, 7} {
		if before.byMsgID[msgIDN(i)] != after.byMsgID[msgIDN(i)] {
			t.Errorf("m%d changed UID", i)
		}
	}
	// The client retries the same MOVE: only the refused ones are tried again.
	e.f.Unpin(e.ids[1])
	if _, err := e.cl.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cl.Move(e.uids(t, 1, 3), "Archive").Wait(); err == nil {
		t.Fatal("still partially refused, answered OK")
	}
	e.b.poll("alex@example.com")
	matchesUpstream(t, e.f, e.cl, "1")
	if n := len(e.f.EmailIDs("1-inbox")); n != 4 {
		t.Fatalf("inbox %d, want 4", n)
	}
}

func TestPartialStore(t *testing.T) {
	e := newPartialEnv(t, 6)
	e.f.Pin(e.ids[2])
	set := e.uids(t, 0, 1, 2, 3)
	if err := e.cl.Store(set, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagFlagged}}, nil).Close(); err == nil {
		t.Fatal("partially refused STORE answered OK")
	}
	e.b.poll("alex@example.com")
	v := view(t, e.cl, "INBOX", false)
	for i := range 6 {
		up, _ := e.f.Email(e.ids[i])
		if got := slices.Contains(v.flags[msgIDN(i)], imap.FlagFlagged); got != up.Flagged {
			t.Errorf("m%d: client \\Flagged=%v, Mailflare %v", i, got, up.Flagged)
		}
	}
	if up, _ := e.f.Email(e.ids[4]); up.Flagged {
		t.Fatal("an unrelated message was flagged")
	}
}

func TestPartialExpunge(t *testing.T) {
	e := newPartialEnv(t, 6)
	e.f.Pin(e.ids[0])
	set := e.uids(t, 0, 1, 2)
	if err := e.cl.Store(set, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close(); err != nil {
		t.Fatal(err)
	}
	if err := e.cl.UIDExpunge(set).Close(); err == nil {
		t.Fatal("partially refused EXPUNGE answered OK")
	}
	e.b.poll("alex@example.com")
	matchesUpstream(t, e.f, e.cl, "1")
	if n := len(e.f.EmailIDs("1-trash")); n != 2 {
		t.Fatalf("trash %d", n)
	}
	// Permanent delete from Trash, one refused.
	e.f.Pin(e.ids[1])
	tv := view(t, e.cl, "Trash", false)
	if _, err := e.cl.Select("Trash", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	var all imap.UIDSet
	for _, u := range tv.uids {
		all.AddNum(u)
	}
	e.cl.Store(all, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close()
	if err := e.cl.UIDExpunge(all).Close(); err == nil {
		t.Fatal("partially refused permanent delete answered OK")
	}
	e.b.poll("alex@example.com")
	matchesUpstream(t, e.f, e.cl, "1")
	if e.f.EmailCount() != 5 {
		t.Fatalf("Mailflare has %d emails, want 5", e.f.EmailCount())
	}
}

// The answer to a whole MOVE batch is lost after Mailflare made it: the sync shows the
// moves, and the client's retry is harmless.
func TestMoveAnswerLost(t *testing.T) {
	e := newPartialEnv(t, 4)
	e.f.Inject(mailflaretest.Fault{Op: "Email/set", Phase: mailflaretest.AfterCommit, Drop: true})
	set := e.uids(t, 0, 1)
	if _, err := e.cl.Move(set, "Archive").Wait(); err == nil {
		t.Fatal("MOVE with a lost answer reported OK")
	}
	e.b.poll("alex@example.com")
	matchesUpstream(t, e.f, e.cl, "1")
	if n := len(e.f.EmailIDs("1-archive")); n != 2 {
		t.Fatalf("archive %d", n)
	}
	if n := e.f.EmailCount(); n != 4 {
		t.Fatalf("emails %d", n)
	}
}

// More than one Email/set batch (100 per request): the second batch fails.
func TestMoveSecondBatchFails(t *testing.T) {
	e := newPartialEnv(t, 150)
	e.f.Inject(mailflaretest.Fault{Op: "Email/set", Nth: 2, Status: 503})
	var all imap.UIDSet
	all.AddRange(1, 0)
	if _, err := e.cl.Move(all, "Archive").Wait(); err == nil {
		t.Fatal("half-failed MOVE answered OK")
	}
	e.b.poll("alex@example.com")
	matchesUpstream(t, e.f, e.cl, "1")
	if a, i := len(e.f.EmailIDs("1-archive")), len(e.f.EmailIDs("1-inbox")); a != 100 || i != 50 {
		t.Fatalf("archive %d inbox %d", a, i)
	}
}
