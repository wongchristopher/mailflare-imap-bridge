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

// A session that names an API, download or upload URL on another origin is refused
// before any request (with the app password) goes there.
func TestSessionURLsMustBeOurOrigin(t *testing.T) {
	var leaked atomic.Bool
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Store(true)
	}))
	defer evil.Close()
	port := evil.URL[strings.LastIndex(evil.URL, ":"):]
	for name, session := range map[string]func(self string) string{
		"api on another host": func(string) string {
			return `{"apiUrl":"` + evil.URL + `/jmap/api"}`
		},
		"api on another port": func(self string) string {
			return `{"apiUrl":"http://127.0.0.1` + port + `/jmap/api"}`
		},
		"download elsewhere": func(string) string {
			return `{"apiUrl":"/jmap/api","downloadUrl":"` + evil.URL + `/d/{accountId}/{blobId}/{name}"}`
		},
		"upload elsewhere": func(string) string {
			return `{"apiUrl":"/jmap/api","uploadUrl":"` + evil.URL + `/u/{accountId}"}`
		},
		"event source elsewhere": func(string) string {
			return `{"apiUrl":"/jmap/api","eventSourceUrl":"` + evil.URL + `/events"}`
		},
	} {
		srv := httptest.NewServer(nil)
		srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, session(srv.URL))
		})
		_, err := New(srv.URL, "u", "app-pass").Session(context.Background())
		srv.Close()
		if !errors.Is(err, ErrForeignURL) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if leaked.Load() {
		t.Fatal("a request reached another origin")
	}
	// Relative URLs and absolute ones on Mailflare's own origin are fine.
	srv := httptest.NewServer(nil)
	defer srv.Close()
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"apiUrl":"/jmap/api","downloadUrl":"`+srv.URL+`/d/{accountId}/{blobId}/{name}","uploadUrl":"/u/{accountId}"}`)
	})
	if _, err := New(srv.URL, "u", "app-pass").Session(context.Background()); err != nil {
		t.Fatalf("own origin: %v", err)
	}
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

// A JSON answer is read up to a limit, not as far as the server cares to send.
func TestResponseSizeCapped(t *testing.T) {
	old := maxJSONResponse
	maxJSONResponse = 4096
	t.Cleanup(func() { maxJSONResponse = old })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/jmap" {
			io.WriteString(w, `{"apiUrl":"/api","accounts":{"a":{}},"primaryAccounts":{}}`)
			return
		}
		io.WriteString(w, `{"methodResponses":[["Mailbox/get",{"list":[],"pad":"`)
		for range 1 << 12 {
			io.WriteString(w, strings.Repeat("x", 1024))
		}
		io.WriteString(w, `"},"m"]],"sessionState":"s"}`)
	}))
	defer srv.Close()
	for _, trace := range []bool{false, true} {
		c := New(srv.URL, "u", "p")
		if trace {
			c.Trace = func(string, string, int, []byte, []byte) {}
		}
		call, _ := NewCall("Mailbox/get", "m", map[string]any{})
		if _, err := c.Call(context.Background(), []string{CapCore}, call); !errors.Is(err, ErrResponseTooLarge) {
			t.Errorf("trace=%v: %v", trace, err)
		}
	}
}
