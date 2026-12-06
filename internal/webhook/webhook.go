// Package webhook receives Mailflare's message.inbound and message.outbound webhooks and uses them only as a
// signal to poll sooner. Nothing in the payload is trusted or stored:
// the mail itself still arrives through the normal sync, so a forged or replayed hook
// can cause at most an extra poll.
package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/mail"
	"strings"
	"sync"
	"time"
)

// Path is where the handler is mounted.
const Path = "/hooks/mailflare"

const (
	maxBody   = 64 << 10
	headerSig = "X-Email-Platform-Signature"
	headerEvt = "X-Email-Platform-Event"
	headerDel = "X-Email-Platform-Delivery"
)

// Poller asks the accounts to check for new mail now. recipients are the addresses
// the hook names (empty: unknown). It returns how many accounts it asked.
type Poller func(recipients []string) int

// Handler serves the webhook. The zero value is not usable; use New.
type Handler struct {
	secret []byte
	poll   Poller
	log    *slog.Logger
	now    func() time.Time

	mu       sync.Mutex
	tokens   float64
	refilled time.Time
	last     time.Time // last valid delivery
	count    int       // valid deliveries since start
	badSig   int
	failures int
	lastFail time.Time
}

// New returns a handler that verifies deliveries with the webhook secret Mailflare showed
// when the webhook was created.
func New(secret string, poll Poller, log *slog.Logger) *Handler {
	if log == nil {
		log = slog.Default()
	}
	return &Handler{secret: []byte(strings.TrimSpace(secret)), poll: poll, log: log, now: time.Now, tokens: burst}
}

// Mailflare is the only legitimate caller, and sends one request per received mail.
const (
	burst      = 30.0
	refillRate = 10.0 // requests per second
)

func (h *Handler) allow() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	if !h.refilled.IsZero() {
		h.tokens += now.Sub(h.refilled).Seconds() * refillRate
		if h.tokens > burst {
			h.tokens = burst
		}
	}
	h.refilled = now
	if h.tokens < 1 {
		return false
	}
	h.tokens--
	return true
}

// Status is shown on /healthz so the operator can see the hook is working.
type Status struct {
	Valid      int        `json:"deliveries"`
	Last       *time.Time `json:"lastDelivery,omitempty"`
	Rejected   int        `json:"rejectedSignatures"`
	Configured bool       `json:"configured"`
	// Mailflare's message.failed events: mail it accepted but then could not send.
	SendFailures    int        `json:"sendFailures"`
	LastSendFailure *time.Time `json:"lastSendFailure,omitempty"`
}

func (h *Handler) Status() Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := Status{Valid: h.count, Rejected: h.badSig, Configured: true, SendFailures: h.failures}
	if !h.lastFail.IsZero() {
		t := h.lastFail
		s.LastSendFailure = &t
	}
	if !h.last.IsZero() {
		t := h.last
		s.Last = &t
	}
	return s
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !h.allow() {
		http.Error(w, "slow down", http.StatusTooManyRequests)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		http.Error(w, "bad body", http.StatusRequestEntityTooLarge)
		return
	}
	if !h.verify(r.Header.Get(headerSig), body) {
		h.mu.Lock()
		h.badSig++
		n := h.badSig
		h.mu.Unlock()
		if n <= 5 || n%100 == 0 { // don't let a scanner fill the log
			h.log.Warn("webhook rejected: bad or missing signature (is BRIDGE_WEBHOOK_SECRET the secret Mailflare showed?)", "rejected", n)
		}
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}

	var ev struct {
		Type string `json:"type"`
		Test bool   `json:"test"`
		Data struct {
			To        json.RawMessage `json:"to"`
			MessageID string          `json:"messageId"`
			Error     string          `json:"error"`
		} `json:"data"`
	}
	_ = json.Unmarshal(body, &ev) // unreadable payload: still a valid, signed nudge; poll everything

	h.mu.Lock()
	h.last = h.now()
	h.count++
	h.mu.Unlock()

	polled := 0
	switch ev.Type {
	case "", "message.inbound":
		var rcpts []string
		if !ev.Test {
			rcpts = addresses(ev.Data.To)
		}
		polled = h.poll(rcpts)
	case "message.outbound":
		// Mail sent from Mailflare's web UI or API files a Sent copy that a mail app should see
		// soon. The event names the recipients, not the sender, so every account checks (cheap:
		// one changes call each). Mail sent through the bridge itself is unaffected: its
		// Mailflare-built copy is held back until the client files its own (imapgw/sent.go).
		polled = h.poll(nil)
	case "message.failed":
		// Mailflare accepted the message (so the mail app already saw "sent") but its provider then
		// refused it. The SMTP session is long over, so the bridge can only make this visible: a
		// warning in the log and a count on /healthz. Every account checks too, in case Mailflare
		// changed the message's folder or flags.
		h.mu.Lock()
		h.failures++
		h.lastFail = h.now()
		h.mu.Unlock()
		h.log.Warn("Mailflare could not send a message it had accepted", "messageId", oneLine(ev.Data.MessageID, 80), "error", oneLine(ev.Data.Error, 300), "test", ev.Test)
		polled = h.poll(nil)
	}
	h.log.Info("webhook received", "event", ev.Type, "test", ev.Test, "delivery", r.Header.Get(headerDel), "accountsPolled", polled)
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) verify(got string, body []byte) bool {
	if len(h.secret) == 0 {
		return false
	}
	want := hmac.New(sha256.New, h.secret)
	want.Write(body)
	sig, err := hex.DecodeString(strings.TrimSpace(got))
	return err == nil && hmac.Equal(sig, want.Sum(nil))
}

// oneLine keeps an untrusted string short and on one line before it goes in the log.
func oneLine(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	if len(s) > max {
		s = s[:max] + "..."
	}
	return s
}

// addresses reads the "to" field, which may be one address or a list, with or without
// display names. Unparseable parts are skipped.
func addresses(raw json.RawMessage) []string {
	var parts []string
	var one string
	var many []string
	switch {
	case json.Unmarshal(raw, &one) == nil:
		parts = []string{one}
	case json.Unmarshal(raw, &many) == nil:
		parts = many
	}
	var out []string
	for _, p := range parts {
		if list, err := mail.ParseAddressList(p); err == nil {
			for _, a := range list {
				out = append(out, strings.ToLower(a.Address))
			}
		}
	}
	return out
}
