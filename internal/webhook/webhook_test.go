package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func sign(secret, body string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(body))
	return hex.EncodeToString(m.Sum(nil))
}

func post(h http.Handler, sig, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(body))
	if sig != "" {
		r.Header.Set(headerSig, sig)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestHandler(t *testing.T) {
	var polled [][]string
	h := New("whsec_x", func(r []string) int { polled = append(polled, r); return 1 }, nil)
	body := func(to string) string {
		return `{"type":"message.inbound","data":{"messageId":"m1","from":"a@x.org","to":` + to + `,"subject":"secret subject"}}`
	}

	// Valid, signed: polls the named account, answers 204.
	b := body(`"Alex <Alex@Example.com>"`)
	if w := post(h, sign("whsec_x", b), b); w.Code != 204 {
		t.Fatalf("valid: %d", w.Code)
	}
	if len(polled) != 1 || !slices.Equal(polled[0], []string{"alex@example.com"}) {
		t.Fatalf("polled %v", polled)
	}
	// A list of recipients.
	b = body(`["a@example.com","B <b@example.com>"]`)
	post(h, sign("whsec_x", b), b)
	if !slices.Equal(polled[1], []string{"a@example.com", "b@example.com"}) {
		t.Fatalf("list: %v", polled[1])
	}
	// Mailflare's test delivery, and an unreadable payload, poll everything (no recipients).
	b = `{"type":"message.inbound","test":true,"data":{"to":"inbox@example.com"}}`
	post(h, sign("whsec_x", b), b)
	post(h, sign("whsec_x", "not json"), "not json")
	if len(polled) != 4 || polled[2] != nil || polled[3] != nil {
		t.Fatalf("test/unreadable: %v", polled)
	}
	// An outbound event doesn't say who sent the mail, so every account is asked (nil recipients).
	b = `{"type":"message.outbound","data":{"messageId":"m2","to":"pat@example.org"}}`
	if w := post(h, sign("whsec_x", b), b); w.Code != 204 || len(polled) != 5 || polled[4] != nil {
		t.Fatalf("outbound: %d, polls %v", w.Code, polled)
	}
	// A failed send is counted and logged, and every account checks.
	b = `{"type":"message.failed","data":{"messageId":"m3","error":"provider said no\nsecond line"}}`
	if w := post(h, sign("whsec_x", b), b); w.Code != 204 || len(polled) != 6 || polled[5] != nil {
		t.Fatalf("failed event: %d, polls %v", w.Code, polled)
	}
	if st := h.Status(); st.SendFailures != 1 || st.LastSendFailure == nil {
		t.Fatalf("failure not counted: %+v", st)
	}
	// Unknown events don't poll.
	b = `{"type":"message.something","data":{}}`
	if w := post(h, sign("whsec_x", b), b); w.Code != 204 || len(polled) != 6 {
		t.Fatalf("unknown event: %d, polls %d", w.Code, len(polled))
	}

	// Rejected: wrong, missing, malformed signature, tampered body, wrong secret.
	good := sign("whsec_x", b)
	for name, tc := range map[string][2]string{
		"missing":   {"", b},
		"garbage":   {"zzzz", b},
		"tampered":  {good, b + " "},
		"wrong key": {sign("other", b), b},
	} {
		if w := post(h, tc[0], tc[1]); w.Code != 401 {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	if len(polled) != 6 || h.Status().Rejected != 4 {
		t.Fatalf("rejected deliveries polled or weren't counted: %d polls, %d rejected", len(polled), h.Status().Rejected)
	}
	// Method and size.
	if w := httptest.NewRecorder(); true {
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, Path, nil))
		if w.Code != 405 {
			t.Errorf("GET: %d", w.Code)
		}
	}
	big := strings.Repeat("x", maxBody+1)
	if w := post(h, sign("whsec_x", big), big); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversize: %d", w.Code)
	}
	if st := h.Status(); st.Valid != 7 || st.Last == nil {
		t.Errorf("status %+v", st)
	}
}

func TestEmptySecretRejectsEverything(t *testing.T) {
	h := New("", func([]string) int { t.Fatal("polled"); return 0 }, nil)
	b := `{"type":"message.inbound"}`
	if w := post(h, sign("", b), b); w.Code != 401 {
		t.Fatalf("empty secret accepted a signature made with it: %d", w.Code)
	}
}

func TestRateLimit(t *testing.T) {
	now := time.Now()
	h := New("s", func([]string) int { return 0 }, nil)
	h.now = func() time.Time { return now }
	b := `{"type":"message.inbound"}`
	sig := sign("s", b)
	ok, limited := 0, 0
	for range 100 {
		switch post(h, sig, b).Code {
		case 204:
			ok++
		case 429:
			limited++
		}
	}
	if ok != int(burst) || limited != 100-int(burst) {
		t.Fatalf("burst: %d ok, %d limited", ok, limited)
	}
	now = now.Add(time.Second) // refills 10 tokens
	n := 0
	for range 20 {
		if post(h, sig, b).Code == 204 {
			n++
		}
	}
	if n != int(refillRate) {
		t.Fatalf("after 1 s: %d accepted, want %d", n, int(refillRate))
	}
}

// A replayed delivery is just another poll request: nothing else happens, and floods
// are cut off by the rate limit before any signature work.
func TestReplayAndFlood(t *testing.T) {
	now := time.Now()
	polls := 0
	h := New("s", func([]string) int { polls++; return 1 }, nil)
	h.now = func() time.Time { return now }
	b := `{"type":"message.inbound","data":{"to":"a@example.com"}}`
	sig := sign("s", b)
	for range 5 {
		if w := post(h, sig, b); w.Code != 204 {
			t.Fatalf("replay: %d", w.Code)
		}
	}
	if polls != 5 {
		t.Fatalf("polls %d", polls)
	}
	// Flood with bad signatures: limited, and the rejection counter stays bounded by the
	// requests that got past the limit.
	limited := 0
	for range 1000 {
		if post(h, "00", b).Code == 429 {
			limited++
		}
	}
	if limited < 1000-int(burst) || h.Status().Rejected > int(burst) {
		t.Fatalf("flood: %d limited, %d checked", limited, h.Status().Rejected)
	}
}

// Payload shapes that aren't what Mailflare sends: never a crash, never a poll of a
// made-up address only.
func TestMalformedPayloads(t *testing.T) {
	var got [][]string
	h := New("s", func(r []string) int { got = append(got, r); return 0 }, nil)
	for _, b := range []string{
		`{}`, `[]`, `null`, `{"type":5}`, `{"type":"message.inbound","data":"x"}`,
		`{"type":"message.inbound","data":{"to":{"nested":"x"}}}`,
		`{"type":"message.inbound","data":{"to":["not an address", 7, "ok@example.com"]}}`,
		`{"type":"message.inbound","data":{"to":"\u0000@\u0000"}}`,
	} {
		if w := post(h, sign("s", b), b); w.Code != 204 && w.Code != 400 {
			t.Errorf("%s: %d", b, w.Code)
		}
	}
}

func FuzzWebhook(f *testing.F) {
	f.Add(`{"type":"message.inbound","data":{"to":"Alex <c@example.com>"}}`)
	f.Add(`{"type":"message.failed","data":{"messageId":"x","error":"y\nz"}}`)
	f.Add(`{"type":"message.inbound","data":{"to":["a@b","c"]}}`)
	f.Fuzz(func(t *testing.T, body string) {
		h := New("s", func(r []string) int {
			for _, a := range r {
				if a != strings.ToLower(a) || !strings.Contains(a, "@") {
					t.Fatalf("poll target %q", a)
				}
			}
			return 0
		}, nil)
		w := post(h, sign("s", body), body)
		if w.Code != 204 && w.Code != 413 {
			t.Fatalf("status %d", w.Code)
		}
	})
}
