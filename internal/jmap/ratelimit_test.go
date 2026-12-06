package jmap

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func shrinkRate(t *testing.T) {
	t.Helper()
	g, m, w, r := rateGapStart, rateGapMax, rateWaitMax, rateMaxRetries
	rateGapStart, rateGapMax, rateWaitMax = time.Millisecond, 4*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { rateGapStart, rateGapMax, rateWaitMax, rateMaxRetries = g, m, w, r })
}

func TestRateLimitRetried(t *testing.T) {
	shrinkRate(t)
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) <= 2 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"error":"Too many attempts"}`))
			return
		}
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "u", "p")
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL, nil)
	var out struct{ OK bool }
	if err := c.doJSON(req, &out); err != nil || !out.OK {
		t.Fatalf("not retried to success: %v %+v", err, out)
	}
	if n.Load() != 3 {
		t.Fatalf("%d requests, want 3", n.Load())
	}
}

func TestRateLimitGivesUp(t *testing.T) {
	shrinkRate(t)
	rateMaxRetries = 3
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"error":"Too many attempts"}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "u", "p")
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	err := c.doJSON(req, new(struct{}))
	var rl *RateLimitError
	if !errors.As(err, &rl) {
		t.Fatalf("got %v, want a RateLimitError", err)
	}
	if n.Load() != 3 {
		t.Fatalf("%d requests, want 3", n.Load())
	}
	if rl.Body == "" {
		t.Fatal("no body in the error")
	}
}

func TestRateLimitBodyReplayed(t *testing.T) {
	shrinkRate(t)
	var n atomic.Int32
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 64)
		k, _ := r.Body.Read(b)
		bodies = append(bodies, string(b[:k]))
		if n.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "u", "p")
	c.session = &Session{APIURL: srv.URL}
	if _, err := c.Call(context.Background(), []string{CapCore}); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 2 || bodies[0] == "" || bodies[0] != bodies[1] {
		t.Fatalf("request body not replayed: %q", bodies)
	}
}
