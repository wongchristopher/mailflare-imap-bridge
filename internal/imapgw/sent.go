package imapgw

import (
	"bytes"
	"net/mail"
	"slices"
	"strings"
	"sync"
	"time"
)

// Sent bookkeeping. Mailflare rebuilds a sent message (attachments
// lost, new Message-ID) and files that in Sent, while the mail app APPENDs its own
// complete copy to Sent after sending. So after a submission the bridge keeps the
// client's bytes, hides Mailflare's rebuild from the IMAP view, and:
//   - when the client APPENDs a message with the same Message-ID, files that copy
//     as the Sent message (same Mailflare email, the client's bytes);
//   - otherwise, after sentHold, shows the message in Sent from the client's bytes.

const (
	sentHold     = 3 * time.Minute
	maxPending   = 50
	maxPendingMB = 64
)

type pendingSent struct {
	messageID string // the client's Message-ID, as in its APPENDed copy
	emailID   string // Mailflare's Sent email
	raw       []byte
	at        time.Time
}

type sentTracker struct {
	mu      sync.Mutex
	pending []*pendingSent
}

func normID(id string) string { return strings.ToLower(strings.TrimSpace(id)) }

// add records a submission, dropping the oldest entries beyond the caps.
func (t *sentTracker) add(p *pendingSent) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pending = append(t.pending, p)
	size := func() (n int) {
		for _, q := range t.pending {
			n += len(q.raw)
		}
		return
	}
	for len(t.pending) > maxPending || (len(t.pending) > 1 && size() > maxPendingMB<<20) {
		t.pending = t.pending[1:]
	}
}

// holds reports whether Mailflare's email is a submission waiting for its APPEND.
func (t *sentTracker) holds(emailID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, p := range t.pending {
		if p.emailID == emailID {
			return true
		}
	}
	return false
}

// take removes and returns the submission whose client Message-ID is messageID.
func (t *sentTracker) take(messageID string) (*pendingSent, bool) {
	id := normID(messageID)
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, p := range t.pending {
		if normID(p.messageID) == id {
			t.pending = append(t.pending[:i], t.pending[i+1:]...)
			return p, true
		}
	}
	return nil, false
}

// expired removes and returns submissions held longer than sentHold.
func (t *sentTracker) expired(now time.Time) []*pendingSent {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out, keep []*pendingSent
	for _, p := range t.pending {
		if now.Sub(p.at) >= sentHold {
			out = append(out, p)
		} else {
			keep = append(keep, p)
		}
	}
	t.pending = keep
	return out
}

// messageIDOf reads the Message-ID header of a raw message.
func messageIDOf(raw []byte) string {
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return ""
	}
	return msg.Header.Get("Message-ID")
}

// Submissions with an unknown outcome: Mailflare's EmailSubmission/set
// has no idempotency key, so when a request fails after it may have reached Mailflare,
// the bridge keeps the draft's id under the client's retry key and checks it before
// sending a retry. Memory only: after a restart a retry is sent again.

const (
	doubtTTL = 24 * time.Hour
	maxDoubt = 100
)

type doubt struct {
	key, draftID string
	at           time.Time
}

type doubtTracker struct {
	mu      sync.Mutex
	list    []doubt
	flights map[string]*flight
}

// flight is the one retry that is resolving a doubt. Others with the same key wait for
// it: two retries must not both find the draft still in Drafts and both send it.
type flight struct {
	done chan struct{}
	sent bool // the message went out (found sent, or the resend was accepted)
}

func (t *doubtTracker) add(key, draftID string, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.list = slices.DeleteFunc(t.list, func(d doubt) bool { return d.key == key || now.Sub(d.at) > doubtTTL })
	t.list = append(t.list, doubt{key, draftID, now})
	if len(t.list) > maxDoubt {
		t.list = t.list[len(t.list)-maxDoubt:]
	}
}

// get returns the doubt for key unless it is older than doubtTTL: after that an
// identical message is a new send, not a retry.
func (t *doubtTracker) get(key string, now time.Time) (doubt, bool) {
	if key == "" {
		return doubt{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, d := range t.list {
		if d.key == key {
			if now.Sub(d.at) > doubtTTL {
				return doubt{}, false
			}
			return d, true
		}
	}
	return doubt{}, false
}

func (t *doubtTracker) remove(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.list = slices.DeleteFunc(t.list, func(d doubt) bool { return d.key == key })
}

// join makes the caller the one resolving key's doubt (leader), or returns the flight
// of whoever already is.
func (t *doubtTracker) join(key string) (f *flight, leader bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if f, ok := t.flights[key]; ok {
		return f, false
	}
	if t.flights == nil {
		t.flights = map[string]*flight{}
	}
	f = &flight{done: make(chan struct{})}
	t.flights[key] = f
	return f, true
}

// finish ends the leader's flight and wakes the waiting retries.
func (t *doubtTracker) finish(key string, f *flight, sent bool) {
	t.mu.Lock()
	f.sent = sent
	delete(t.flights, key)
	t.mu.Unlock()
	close(f.done)
}
