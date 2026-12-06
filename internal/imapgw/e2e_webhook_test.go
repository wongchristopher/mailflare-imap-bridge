package imapgw

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mailflare-imap-bridge/internal/webhook"
)

// A signed webhook makes new mail visible over IMAP at once, with the regular poll an hour away.
func TestWebhookTriggersSync(t *testing.T) {
	e := newWriteEnv(t)
	h := webhook.New("whsec_test", e.srv.PollAccounts, nil)
	send := func(body string) int {
		m := hmac.New(sha256.New, []byte("whsec_test"))
		m.Write([]byte(body))
		r := httptest.NewRequest(http.MethodPost, webhook.Path, strings.NewReader(body))
		r.Header.Set("X-Email-Platform-Signature", hex.EncodeToString(m.Sum(nil)))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	inbox := func() uint32 {
		sel, err := e.cl.Select("INBOX", nil).Wait()
		if err != nil {
			t.Fatal(err)
		}
		return sel.NumMessages
	}
	waitInbox := func(want uint32) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for inbox() != want {
			if time.Now().After(deadline) {
				t.Fatalf("INBOX still has %d messages, want %d", inbox(), want)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	if inbox() != 3 {
		t.Fatalf("start: %d messages", inbox())
	}

	// New mail for this account (named in the hook) shows up without any manual poll.
	e.f.Deliver("1-inbox", []byte("From: a@example.org\r\nTo: alex@example.com\r\nSubject: hook 1\r\nMessage-ID: <h1@example.org>\r\n\r\nx\r\n"))
	if code := send(`{"type":"message.inbound","data":{"messageId":"x","to":"Alex <alex@example.com>"}}`); code != 204 {
		t.Fatalf("hook: %d", code)
	}
	waitInbox(4)

	// A hook naming an address we don't serve still polls (we poll everyone then).
	e.f.Deliver("1-inbox", []byte("From: a@example.org\r\nTo: alex@example.com\r\nSubject: hook 2\r\nMessage-ID: <h2@example.org>\r\n\r\nx\r\n"))
	send(`{"type":"message.inbound","data":{"to":"someone@else.test"}}`)
	waitInbox(5)

	// A forged hook does nothing.
	e.f.Deliver("1-inbox", []byte("From: a@example.org\r\nTo: alex@example.com\r\nSubject: hook 3\r\nMessage-ID: <h3@example.org>\r\n\r\nx\r\n"))
	r := httptest.NewRequest(http.MethodPost, webhook.Path, strings.NewReader(`{"type":"message.inbound"}`))
	r.Header.Set("X-Email-Platform-Signature", strings.Repeat("0", 64))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	time.Sleep(500 * time.Millisecond)
	if w.Code != 401 || inbox() != 5 {
		t.Fatalf("forged hook: status %d, %d messages", w.Code, inbox())
	}
}
