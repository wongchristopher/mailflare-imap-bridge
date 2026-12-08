package jmap

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// A redirect to another origin (host, port or scheme) never carries the app password
// there. Go's own rule only looks at the host name, so another port on the same host
// (or http on the same host) would get it.
func TestRedirectDoesNotForwardCredentials(t *testing.T) {
	var leaked atomic.Bool
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked.Store(true)
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer evil.Close()
	port := evil.URL[strings.LastIndex(evil.URL, ":"):]
	for _, target := range []string{evil.URL, "http://localhost" + port} {
		good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target+"/jmap/session", http.StatusTemporaryRedirect)
		}))
		_, err := New(good.URL, "u", "app-pass").Session(context.Background())
		good.Close()
		if !errors.Is(err, ErrForeignRedirect) {
			t.Errorf("redirect to %s: %v", target, err)
		}
	}
	if leaked.Load() {
		t.Fatal("Authorization sent to another origin")
	}
	// Mailflare's own redirect (same origin) still works: TestSessionCallDownload.
}

// Responses that don't fit the request are errors, never silently empty results.
func TestMalformedResponses(t *testing.T) {
	for name, body := range map[string]string{
		"not json":          `<html>oops</html>`,
		"truncated":         `{"methodResponses":[["Mailbox/get",{"list":[`,
		"no response":       `{"methodResponses":[],"sessionState":"s"}`,
		"other call id":     `{"methodResponses":[["Mailbox/get",{"list":[]},"zzz"]],"sessionState":"s"}`,
		"bad invocation":    `{"methodResponses":[["Mailbox/get",{}]],"sessionState":"s"}`,
		"error object":      `{"methodResponses":[["error",{"type":"serverFail"},"m"]],"sessionState":"s"}`,
		"unreadable error":  `{"methodResponses":[["error","nope","m"]],"sessionState":"s"}`,
		"wrong result type": `{"methodResponses":[["Mailbox/get",{"list":"nope"},"m"]],"sessionState":"s"}`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/.well-known/jmap" {
				io.WriteString(w, `{"apiUrl":"/api","accounts":{"a":{}},"primaryAccounts":{}}`)
				return
			}
			io.WriteString(w, body)
		}))
		c := New(srv.URL, "u", "p")
		call, _ := NewCall("Mailbox/get", "m", map[string]any{})
		resp, err := c.Call(context.Background(), []string{CapCore}, call)
		if err == nil {
			var out GetResponse[Mailbox]
			err = resp.Decode("m", &out)
		}
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
		srv.Close()
	}
}

func FuzzResponseDecode(f *testing.F) {
	f.Add(`{"methodResponses":[["Email/get",{"list":[{"id":"e1","mailboxIds":{"m":true}}],"notFound":[]},"c"]]}`)
	f.Add(`{"methodResponses":[["error",{"type":"cannotCalculateChanges"},"c"]]}`)
	f.Add(`{"methodResponses":[["Email/changes",{"newState":"","created":null},"c"]]}`)
	f.Fuzz(func(t *testing.T, body string) {
		var r Response
		if json.Unmarshal([]byte(body), &r) != nil {
			return
		}
		var g GetResponse[Email]
		_ = r.Decode("c", &g)
		var ch ChangesResponse
		_ = r.Decode("c", &ch)
		var q QueryResponse
		_ = r.Decode("c", &q)
	})
}

func FuzzSessionURLs(f *testing.F) {
	f.Add("/jmap/api", "/d/{accountId}/{blobId}/{name}?type={type}")
	f.Add("https://other.example/api", "")
	f.Fuzz(func(t *testing.T, api, dl string) {
		c := New("https://mailflare.example", "u", "p")
		got := c.absolute(api)
		if strings.HasPrefix(api, "/") && !strings.HasPrefix(got, "https://mailflare.example/") {
			t.Fatalf("relative %q became %q", api, got)
		}
		_ = c.absolute(dl)
	})
}
