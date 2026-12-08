// Package jmap is a small hand-written JMAP client (RFC 8620 core, RFC 8621 mail).
//
// It deliberately covers only what the bridge needs: session discovery, batched
// method calls, and blob download. Callers are responsible for chunking to the
// server's limits (Mailflare: get 200, set 100, query 250, 32 calls/request).
package jmap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	CapCore       = "urn:ietf:params:jmap:core"
	CapMail       = "urn:ietf:params:jmap:mail"
	CapSubmission = "urn:ietf:params:jmap:submission"
)

// ErrUnauthorized means the app password is wrong or was revoked. Mailflare deletes
// every app password when the account password or 2FA changes.
var ErrUnauthorized = errors.New("jmap: unauthorized (app password wrong or revoked)")

// maxJSONResponse bounds the JSON the bridge will read from Mailflare in one response
// (pages of 200 emails with short previews are well under 1 MiB). A variable for tests.
var maxJSONResponse int64 = 64 << 20

// ErrResponseTooLarge means Mailflare's JSON answer was bigger than the bridge will read.
var ErrResponseTooLarge = errors.New("jmap: response too large")

// ErrTooLarge means Mailflare refused an upload or request as too large (HTTP 413).
var ErrTooLarge = errors.New("jmap: too large")

// RateLimitError means Mailflare answered HTTP 429 and the client's own retries ran out.
type RateLimitError struct {
	RetryAfter time.Duration // what Mailflare asked for (0 if it didn't say)
	Body       string
}

func (e *RateLimitError) Error() string { return "HTTP 429: " + e.Body }

// The client slows itself down after a 429 and speeds up again as requests succeed.
// Variables, not constants, so tests can shrink them.
var (
	rateGapStart   = 150 * time.Millisecond // gap between requests after the first 429
	rateGapMax     = 2 * time.Second
	rateWaitMax    = 60 * time.Second // longest single wait for a Retry-After
	rateMaxRetries = 8
)

type Client struct {
	BaseURL  string
	Username string // Mailflare accepts any username with an app password
	Password string // the app password; never log it
	HTTP     *http.Client

	// Trace, if set, receives every JSON exchange (session GET and API POSTs) after it
	// completes. reqBody is nil for GETs. Blob downloads are not traced. Credentials
	// are never passed to it.
	Trace func(method, url string, status int, reqBody, respBody []byte)

	session *Session

	mu        sync.Mutex // guards the pacing state below
	notBefore time.Time  // nothing is sent before this (a Retry-After applies to every request)
	gap       time.Duration
	last      time.Time
}

func New(baseURL, username, password string) *Client {
	return &Client{
		BaseURL:  strings.TrimRight(baseURL, "/"),
		Username: username,
		Password: password,
		HTTP:     &http.Client{Timeout: 15 * time.Second},
	}
}

type Account struct {
	Name                string                     `json:"name"`
	IsPersonal          bool                       `json:"isPersonal"`
	IsReadOnly          bool                       `json:"isReadOnly"`
	AccountCapabilities map[string]json.RawMessage `json:"accountCapabilities"`
}

type Session struct {
	Capabilities    map[string]json.RawMessage `json:"capabilities"`
	Accounts        map[string]Account         `json:"accounts"`
	PrimaryAccounts map[string]string          `json:"primaryAccounts"`
	Username        string                     `json:"username"`
	APIURL          string                     `json:"apiUrl"`
	DownloadURL     string                     `json:"downloadUrl"`
	UploadURL       string                     `json:"uploadUrl"`
	EventSourceURL  string                     `json:"eventSourceUrl"`
	State           string                     `json:"state"`
}

// Session fetches (and caches) the JMAP session. Mailflare redirects an
// unauthenticated GET of /.well-known/jmap to /jmap/session; Go's client keeps the
// Authorization header on same-host redirects.
func (c *Client) Session(ctx context.Context) (*Session, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/.well-known/jmap", nil)
	if err != nil {
		return nil, err
	}
	var s Session
	if err := c.doJSON(req, &s); err != nil {
		return nil, fmt.Errorf("jmap session: %w", err)
	}
	s.APIURL = c.absolute(s.APIURL)
	s.DownloadURL = c.absolute(s.DownloadURL)
	s.UploadURL = c.absolute(s.UploadURL)
	s.EventSourceURL = c.absolute(s.EventSourceURL)
	// Every request to these URLs carries the app password, so a session that points
	// them anywhere but Mailflare's own origin would hand the password to that server.
	for name, u := range map[string]string{"apiUrl": s.APIURL, "downloadUrl": s.DownloadURL, "uploadUrl": s.UploadURL, "eventSourceUrl": s.EventSourceURL} {
		if err := c.checkOrigin(u); err != nil {
			return nil, fmt.Errorf("jmap session: %s: %w", name, err)
		}
	}
	if s.APIURL == "" {
		return nil, errors.New("jmap session: server returned no apiUrl")
	}
	c.session = &s
	return &s, nil
}

// MailAccountID returns the primary mail account, or the only/first account.
func (s *Session) MailAccountID() (string, error) {
	if id := s.PrimaryAccounts[CapMail]; id != "" {
		return id, nil
	}
	for id := range s.Accounts {
		return id, nil
	}
	return "", errors.New("jmap: session has no accounts")
}

// Invocation is one JMAP method call or response: [name, arguments, callId].
type Invocation struct {
	Name   string
	Args   json.RawMessage
	CallID string
}

func NewCall(name, callID string, args any) (Invocation, error) {
	b, err := json.Marshal(args)
	return Invocation{Name: name, Args: b, CallID: callID}, err
}

func (i Invocation) MarshalJSON() ([]byte, error) {
	return json.Marshal([]any{i.Name, i.Args, i.CallID})
}

func (i *Invocation) UnmarshalJSON(b []byte) error {
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	if len(raw) != 3 {
		return fmt.Errorf("jmap: invocation has %d elements, want 3", len(raw))
	}
	if err := json.Unmarshal(raw[0], &i.Name); err != nil {
		return err
	}
	i.Args = raw[1]
	return json.Unmarshal(raw[2], &i.CallID)
}

type Request struct {
	Using       []string     `json:"using"`
	MethodCalls []Invocation `json:"methodCalls"`
}

type Response struct {
	MethodResponses []Invocation `json:"methodResponses"`
	SessionState    string       `json:"sessionState"`
}

// MethodError is a per-call error (["error", {"type": ...}, callId]), e.g.
// cannotCalculateChanges, invalidArguments, forbidden, tooLarge.
type MethodError struct {
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Properties  []string `json:"properties,omitempty"`
}

func (e *MethodError) Error() string {
	if e.Description != "" {
		return "jmap: " + e.Type + ": " + e.Description
	}
	return "jmap: " + e.Type
}

// Decode unmarshals the first response for callID into v, or returns its MethodError.
func (r *Response) Decode(callID string, v any) error {
	for _, inv := range r.MethodResponses {
		if inv.CallID != callID {
			continue
		}
		if inv.Name == "error" {
			me := &MethodError{}
			if err := json.Unmarshal(inv.Args, me); err != nil {
				return fmt.Errorf("jmap: unreadable error for %q: %w", callID, err)
			}
			return me
		}
		return json.Unmarshal(inv.Args, v)
	}
	return fmt.Errorf("jmap: no response for call %q", callID)
}

// Call sends one JMAP request. Mailflare allows at most 32 calls per request and
// 4 concurrent requests per client.
func (c *Client) Call(ctx context.Context, using []string, calls ...Invocation) (*Response, error) {
	if c.session == nil {
		if _, err := c.Session(ctx); err != nil {
			return nil, err
		}
	}
	body, err := json.Marshal(Request{Using: using, MethodCalls: calls})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.session.APIURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	var resp Response
	if err := c.doJSONBody(req, body, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Download streams a blob (the raw RFC 5322 message for an Email's blobId).
// The caller must close the returned body.
func (c *Client) Download(ctx context.Context, accountID, blobID string) (io.ReadCloser, error) {
	if c.session == nil {
		if _, err := c.Session(ctx); err != nil {
			return nil, err
		}
	}
	u := strings.NewReplacer(
		"{accountId}", url.PathEscape(accountID),
		"{blobId}", url.PathEscape(blobID),
		"{name}", "message.eml",
		"{type}", url.QueryEscape("message/rfc822"),
	).Replace(c.session.DownloadURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.send(req)
	if err != nil {
		return nil, err
	}
	if err := statusError(resp); err != nil {
		resp.Body.Close()
		return nil, err
	}
	return resp.Body, nil
}

// UploadResponse is the server's reply to a blob upload (RFC 8620 §6.1).
type UploadResponse struct {
	AccountID string `json:"accountId"`
	BlobID    string `json:"blobId"`
	Type      string `json:"type"`
	Size      int64  `json:"size"`
}

// Upload stores body as a blob (for Email/import, the raw message/rfc822).
func (c *Client) Upload(ctx context.Context, accountID, contentType string, body []byte) (*UploadResponse, error) {
	if c.session == nil {
		if _, err := c.Session(ctx); err != nil {
			return nil, err
		}
	}
	u := strings.ReplaceAll(c.session.UploadURL, "{accountId}", url.PathEscape(accountID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	var out UploadResponse
	if err := c.doJSON(req, &out); err != nil {
		return nil, fmt.Errorf("upload: %w", err)
	}
	return &out, nil
}

// pace blocks until a request may go out: after any Retry-After, and at least c.gap after the last one.
func (c *Client) pace(ctx context.Context) error {
	c.mu.Lock()
	now := time.Now()
	at := c.notBefore
	if next := c.last.Add(c.gap); next.After(at) {
		at = next
	}
	if at.Before(now) {
		at = now
	}
	c.last = at // reserve the slot so concurrent callers queue behind each other
	c.mu.Unlock()
	if d := time.Until(at); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
	return nil
}

func (c *Client) rateLimited(wait time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if until := time.Now().Add(wait); until.After(c.notBefore) {
		c.notBefore = until
	}
	c.gap = min(max(c.gap*2, rateGapStart), rateGapMax)
}

func (c *Client) succeeded() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gap > 0 {
		c.gap = c.gap * 9 / 10
		if c.gap < 10*time.Millisecond {
			c.gap = 0
		}
	}
}

func retryAfter(resp *http.Response) time.Duration {
	if v := resp.Header.Get("Retry-After"); v != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && secs >= 0 {
			return time.Duration(secs) * time.Second
		}
		if t, err := http.ParseTime(v); err == nil {
			return max(time.Until(t), 0)
		}
	}
	return 0
}

// send does one request, waiting and retrying when Mailflare answers 429 (it refused the request
// before acting on it, so repeating it is safe). After rateMaxRetries the 429 response is returned.
func (c *Client) send(req *http.Request) (*http.Response, error) {
	req.SetBasicAuth(c.Username, c.Password)
	req.Header.Set("Accept", "application/json")
	ctx := req.Context()
	hc := *c.HTTP
	hc.CheckRedirect = sameOrigin
	for attempt := 0; ; attempt++ {
		if err := c.pace(ctx); err != nil {
			return nil, err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusTooManyRequests {
			c.succeeded()
			return resp, nil
		}
		wait := retryAfter(resp)
		if wait == 0 {
			wait = min(time.Duration(1<<min(attempt, 5))*time.Second, rateWaitMax)
		}
		wait = min(wait, rateWaitMax)
		c.rateLimited(wait)
		if attempt+1 >= rateMaxRetries || (req.Body != nil && req.GetBody == nil) {
			resp.Header.Set("Retry-After", strconv.Itoa(int(wait/time.Second)))
			return resp, nil // statusError turns it into a RateLimitError
		}
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if req.GetBody != nil {
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			req = req.Clone(ctx)
			req.Body = body
		}
	}
}

// checkOrigin returns ErrForeignURL unless u (empty is fine) has the scheme, host and
// port of the configured Mailflare URL.
func (c *Client) checkOrigin(u string) error {
	if u == "" {
		return nil
	}
	base, err := url.Parse(c.BaseURL)
	if err != nil {
		return err
	}
	got, err := url.Parse(u)
	if err != nil || got.Scheme != base.Scheme || !strings.EqualFold(got.Host, base.Host) {
		return fmt.Errorf("%w: %s", ErrForeignURL, redact(u))
	}
	return nil
}

// redact keeps a URL's origin and path for an error message, dropping credentials and query.
func redact(u string) string {
	if p, err := url.Parse(u); err == nil {
		return p.Scheme + "://" + p.Host + p.Path
	}
	return "(unparseable URL)"
}

// ErrForeignURL means Mailflare's session named a URL on another origin.
var ErrForeignURL = errors.New("jmap: session URL on another origin refused")

// ErrForeignRedirect means Mailflare redirected a request elsewhere than its own origin.
var ErrForeignRedirect = errors.New("jmap: redirect to another origin refused")

// sameOrigin follows a redirect only to the same scheme, host and port. Go's client keeps
// the Authorization header on a redirect to the same host name even on another port or
// from https to http, which would hand the app password to another service or send it
// in the clear. Mailflare only redirects within itself (/.well-known/jmap -> /jmap/session).
func sameOrigin(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("jmap: too many redirects")
	}
	from := via[0].URL
	if req.URL.Scheme != from.Scheme || req.URL.Host != from.Host {
		return fmt.Errorf("%w: %s", ErrForeignRedirect, req.URL.Redacted())
	}
	return nil
}

func (c *Client) doJSON(req *http.Request, v any) error { return c.doJSONBody(req, nil, v) }

func (c *Client) doJSONBody(req *http.Request, reqBody []byte, v any) error {
	resp, err := c.send(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if c.Trace == nil {
		if err := statusError(resp); err != nil {
			return err
		}
		lr := &io.LimitedReader{R: resp.Body, N: maxJSONResponse + 1}
		if err := json.NewDecoder(lr).Decode(v); err != nil {
			if lr.N <= 0 {
				return ErrResponseTooLarge
			}
			return err
		}
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONResponse+1))
	if err != nil {
		return err
	}
	if int64(len(b)) > maxJSONResponse {
		return ErrResponseTooLarge
	}
	c.Trace(req.Method, req.URL.String(), resp.StatusCode, reqBody, b)
	resp.Body = io.NopCloser(bytes.NewReader(b))
	if err := statusError(resp); err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func statusError(resp *http.Response) error {
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return ErrUnauthorized
	case resp.StatusCode == http.StatusTooManyRequests:
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return &RateLimitError{RetryAfter: retryAfter(resp), Body: string(bytes.TrimSpace(snippet))}
	case resp.StatusCode == http.StatusRequestEntityTooLarge:
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%w: HTTP 413: %s", ErrTooLarge, bytes.TrimSpace(snippet))
	case resp.StatusCode >= 300:
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(snippet))
	}
	return nil
}

// absolute turns a server-relative URL ("/jmap/api") into an absolute one. It uses
// string concatenation on purpose: URL templates contain {braces} that url.URL
// would percent-encode.
func (c *Client) absolute(u string) string {
	if strings.HasPrefix(u, "/") {
		return c.BaseURL + u
	}
	return u
}
