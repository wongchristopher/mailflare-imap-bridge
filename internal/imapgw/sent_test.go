package imapgw

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ProtonMail/gluon/connector"
	"github.com/ProtonMail/gluon/imap"

	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

func clientMessage(n int, attachment bool) []byte {
	b := fmt.Sprintf("From: alex@example.com\r\nTo: far@example.org\r\nSubject: sent %d\r\nMessage-ID: <c%d@client>\r\nDate: Mon, 1 Jun 2026 10:00:00 +0000\r\n", n, n)
	if attachment {
		return fmt.Appendf(nil, "%sContent-Type: multipart/mixed; boundary=B\r\n\r\n--B\r\nContent-Type: text/plain\r\n\r\nbody\r\n--B\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=a.pdf\r\n\r\nPDFDATA\r\n--B--\r\n", b)
	}
	return fmt.Appendf(nil, "%s\r\nbody\r\n", b)
}

func TestSentBookkeeping(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	defer f.Close()
	c := New("alex@example.com", Options{MailflareURL: f.URL, HTTP: f.Client(), PollInterval: time.Hour, StatePath: t.TempDir() + "/s.json"})
	now := time.Now()
	c.now = func() time.Time { return now }
	g := runFakeGluon(ctx, c)
	go c.Run(ctx)
	synced := c.Synced()
	c.Authorize(ctx, "alex@example.com", []byte("pw"))
	<-synced
	poll := func() {
		t.Helper()
		synced := c.Synced()
		c.PollNow()
		select {
		case <-synced:
		case <-time.After(10 * time.Second):
			t.Fatal("poll did not finish")
		}
	}
	sentMsgs := func() map[string]string {
		_, msgs := g.snapshot()
		out := map[string]string{}
		for id, box := range msgs {
			if box == "1-sent" {
				out[id] = box
			}
		}
		return out
	}

	// 1. Submission, then the client's APPEND with the same Message-ID: Mailflare's
	// rebuild stays hidden, the APPEND becomes that Sent message with the client's bytes.
	m1 := clientMessage(1, true)
	id1, err := c.Submit(ctx, m1, "<c1@client>", "k1")
	if err != nil {
		t.Fatal(err)
	}
	poll()
	if len(sentMsgs()) != 0 {
		t.Fatal("Mailflare's rebuilt copy was shown before the client's APPEND")
	}
	msg, lit, err := c.CreateMessage(ctx, nil, "1-sent", m1, imap.NewFlagSet(imap.FlagSeen), time.Time{})
	if err != nil {
		t.Fatalf("APPEND to Sent: %v", err)
	}
	if string(msg.ID) != id1 || !bytes.Equal(lit, m1) {
		t.Fatalf("APPEND filed id %s (want %s), bytes equal %v", msg.ID, id1, bytes.Equal(lit, m1))
	}
	poll()
	if len(sentMsgs()) != 0 { // gluon creates it itself from CreateMessage's result; the poll must add nothing
		t.Fatalf("poll created a duplicate: %v", sentMsgs())
	}
	if _, _, err := c.CreateMessage(ctx, nil, "1-sent", m1, imap.NewFlagSet(), time.Time{}); !errors.Is(err, connector.ErrOperationNotAllowed) {
		t.Fatalf("second APPEND of the same message: %v", err)
	}

	// 2. APPEND to Sent without a submission: refused.
	if _, _, err := c.CreateMessage(ctx, nil, "1-sent", clientMessage(9, false), imap.NewFlagSet(), time.Time{}); !errors.Is(err, connector.ErrOperationNotAllowed) {
		t.Fatalf("APPEND without a submission: %v", err)
	}

	// 3. Submission whose client never APPENDs: after the hold the message shows up in
	// Sent from the client's bytes (attachment intact), once.
	m2 := clientMessage(2, true)
	id2, err := c.Submit(ctx, m2, "<c2@client>", "k2")
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(sentHold - time.Second)
	poll()
	if len(sentMsgs()) != 0 {
		t.Fatal("shown before the hold ended")
	}
	now = now.Add(2 * time.Second)
	poll()
	got := sentMsgs()
	if _, ok := got[id2]; !ok || len(got) != 1 {
		t.Fatalf("after the hold: %v", got)
	}
	if !bytes.Equal(g.lits[id2], m2) {
		t.Fatal("Sent message isn't the client's bytes")
	}
	poll()
	if g.creates != 0+len(g.lits) || len(sentMsgs()) != 1 {
		t.Fatalf("duplicate after another poll: %v", sentMsgs())
	}
}
