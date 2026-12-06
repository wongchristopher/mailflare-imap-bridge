package jmap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestInvocationRoundTrip(t *testing.T) {
	call, err := NewCall("Mailbox/get", "m", map[string]any{"accountId": "a1"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(call)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(b), `["Mailbox/get",{"accountId":"a1"},"m"]`; got != want {
		t.Fatalf("marshal = %s, want %s", got, want)
	}
	var back Invocation
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.Name != "Mailbox/get" || back.CallID != "m" {
		t.Fatalf("round trip lost data: %+v", back)
	}
}

func TestDecodeMethodError(t *testing.T) {
	var r Response
	raw := `{"methodResponses":[["error",{"type":"cannotCalculateChanges"},"c"]],"sessionState":"s"}`
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatal(err)
	}
	var me *MethodError
	if err := r.Decode("c", &struct{}{}); !errors.As(err, &me) || me.Type != "cannotCalculateChanges" {
		t.Fatalf("want cannotCalculateChanges MethodError, got %v", err)
	}
}

// fakeServer mimics Mailflare's discovery redirect, relative URLs and Basic auth.
func fakeServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	auth := func(w http.ResponseWriter, r *http.Request) bool {
		if _, pw, ok := r.BasicAuth(); !ok || pw != "app-pass" {
			w.WriteHeader(http.StatusUnauthorized)
			return false
		}
		return true
	}
	mux.HandleFunc("/.well-known/jmap", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/jmap/session", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/jmap/session", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		io.WriteString(w, `{"apiUrl":"/jmap/api","downloadUrl":"/jmap/download/{accountId}/{blobId}/{name}?type={type}",
			"uploadUrl":"/jmap/upload/{accountId}",
			"accounts":{"a1":{"name":"me@example.com","isPersonal":true}},"primaryAccounts":{"urn:ietf:params:jmap:mail":"a1"},"state":"s1"}`)
	})
	mux.HandleFunc("/jmap/api", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		io.WriteString(w, `{"methodResponses":[["Mailbox/get",{"accountId":"a1","state":"m1","list":[{"id":"mb1","name":"Inbox","role":"inbox","totalEmails":3,"unreadEmails":1}]},"m"]],"sessionState":"s1"}`)
	})
	mux.HandleFunc("/jmap/download/a1/b1/message.eml", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		io.WriteString(w, "Subject: hi\r\n\r\nbody\r\n")
	})
	mux.HandleFunc("POST /jmap/upload/a1", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		b, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"accountId":"a1","blobId":"up-1","type":%q,"size":%d}`, r.Header.Get("Content-Type"), len(b))
	})
	return httptest.NewServer(mux)
}

func TestSessionCallDownload(t *testing.T) {
	srv := fakeServer(t)
	defer srv.Close()
	ctx := context.Background()

	c := New(srv.URL, "me@example.com", "app-pass")
	s, err := c.Session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s.APIURL != srv.URL+"/jmap/api" {
		t.Fatalf("apiUrl not made absolute: %q", s.APIURL)
	}
	acct, _ := s.MailAccountID()

	call, _ := NewCall("Mailbox/get", "m", map[string]any{"accountId": acct})
	resp, err := c.Call(ctx, []string{CapCore, CapMail}, call)
	if err != nil {
		t.Fatal(err)
	}
	var mbs GetResponse[Mailbox]
	if err := resp.Decode("m", &mbs); err != nil {
		t.Fatal(err)
	}
	if len(mbs.List) != 1 || *mbs.List[0].Role != "inbox" {
		t.Fatalf("unexpected mailboxes: %+v", mbs.List)
	}

	body, err := c.Download(ctx, acct, "b1")
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	raw, _ := io.ReadAll(body)
	if string(raw) != "Subject: hi\r\n\r\nbody\r\n" {
		t.Fatalf("download = %q", raw)
	}
}

func TestUnauthorized(t *testing.T) {
	srv := fakeServer(t)
	defer srv.Close()
	_, err := New(srv.URL, "x", "wrong").Session(context.Background())
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("want ErrUnauthorized, got %v", err)
	}
}

func TestTrace(t *testing.T) {
	srv := fakeServer(t)
	defer srv.Close()
	ctx := context.Background()

	type ex struct {
		method   string
		status   int
		req, rsp string
	}
	var got []ex
	c := New(srv.URL, "me@example.com", "app-pass")
	c.Trace = func(method, _ string, status int, req, rsp []byte) {
		got = append(got, ex{method, status, string(req), string(rsp)})
	}
	s, err := c.Session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	acct, _ := s.MailAccountID()
	call, _ := NewCall("Mailbox/get", "m", map[string]any{"accountId": acct})
	resp, err := c.Call(ctx, []string{CapCore, CapMail}, call)
	if err != nil {
		t.Fatal(err)
	}
	var mbs GetResponse[Mailbox]
	if err := resp.Decode("m", &mbs); err != nil || len(mbs.List) != 1 {
		t.Fatalf("decode after trace: %v %+v", err, mbs)
	}
	if len(got) != 2 || got[0].method != "GET" || got[0].req != "" || got[1].method != "POST" {
		t.Fatalf("trace = %+v", got)
	}
	if !json.Valid([]byte(got[1].req)) || !json.Valid([]byte(got[1].rsp)) || got[1].status != 200 {
		t.Fatalf("trace bodies: %+v", got[1])
	}
	for _, e := range got {
		if strings.Contains(e.req+e.rsp, "app-pass") {
			t.Fatal("password leaked into trace")
		}
	}
}

func TestUpload(t *testing.T) {
	srv := fakeServer(t)
	defer srv.Close()
	c := New(srv.URL, "me@example.com", "app-pass")
	up, err := c.Upload(context.Background(), "a1", "message/rfc822", []byte("Subject: x\r\n\r\nhi\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	if up.BlobID != "up-1" || up.Size != 18 || up.Type != "message/rfc822" {
		t.Fatalf("upload = %+v", up)
	}
}
