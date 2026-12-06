package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// recorder writes every JMAP exchange to dir as NNN-<methods>.json, scrubbed of
// personal data so the files can become fixtures for the fake Mailflare server.
// Ids, states, sizes, dates, keywords and folder names are kept;
// addresses, display names, subjects, previews, Message-IDs, body text and the
// server hostname are replaced with stable placeholders.
type recorder struct {
	dir string
	mu  sync.Mutex
	n   int
	sc  *scrubber
}

func newRecorder(dir, baseURL string) (*recorder, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	host := ""
	if u, err := url.Parse(baseURL); err == nil {
		host = u.Host
	}
	return &recorder{dir: dir, sc: newScrubber(host)}, nil
}

func (r *recorder) trace(method, rawURL string, status int, req, rsp []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.n++
	name := "session"
	if req != nil {
		name = strings.ReplaceAll(strings.Join(methodNames(req), "+"), "/", "_")
	}
	rec := map[string]any{
		"method":   method,
		"url":      r.sc.str(rawURL),
		"status":   status,
		"request":  r.sc.json(req),
		"response": r.sc.json(rsp),
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // keep "Name <addr>" readable
	enc.SetIndent("", "  ")
	_ = enc.Encode(rec)
	path := filepath.Join(r.dir, fmt.Sprintf("%03d-%s.json", r.n, name))
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "record:", err)
	}
}

func methodNames(req []byte) []string {
	var body struct {
		MethodCalls [][]json.RawMessage `json:"methodCalls"`
	}
	_ = json.Unmarshal(req, &body)
	var out []string
	for _, c := range body.MethodCalls {
		var n string
		if len(c) > 0 && json.Unmarshal(c[0], &n) == nil {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return []string{"api"}
	}
	return out
}

var emailRE = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)

// scrubber replaces personal data with placeholders that are stable across a run,
// so the same address or Message-ID maps to the same placeholder in every file.
type scrubber struct {
	host  string
	addrs map[string]string // lower-cased address -> userN@example.com
	names map[string]string // address -> "Person N"
	msgID map[string]string
	subjN int
}

func newScrubber(host string) *scrubber {
	return &scrubber{host: host, addrs: map[string]string{}, names: map[string]string{}, msgID: map[string]string{}}
}

func (s *scrubber) json(b []byte) any {
	if b == nil {
		return nil
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return s.str(string(b))
	}
	return s.walk("", v)
}

func (s *scrubber) walk(key string, v any) any {
	switch t := v.(type) {
	case map[string]any:
		_, isAddr := t["email"]
		out := make(map[string]any, len(t))
		for k, val := range t {
			if isAddr && k == "name" {
				if e, ok := t["email"].(string); ok {
					out[k] = s.person(e)
					continue
				}
			}
			out[k] = s.walk(k, val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = s.walk(key, val)
		}
		return out
	case string:
		switch key {
		case "subject":
			s.subjN++
			return fmt.Sprintf("Subject %d", s.subjN)
		case "preview", "value":
			return "[scrubbed]"
		case "messageId", "inReplyTo", "references":
			return s.mid(t)
		}
		return s.str(t)
	}
	return v
}

// str scrubs free text: addresses anywhere in it, and the server hostname. A whole
// "Display Name <addr>" string (Mailflare's top-level mailbox names) loses the name too.
func (s *scrubber) str(in string) string {
	if a, err := mail.ParseAddress(in); err == nil && a.Name != "" && strings.Contains(in, "<") {
		return s.person(a.Address) + " <" + s.addr(a.Address) + ">"
	}
	out := emailRE.ReplaceAllStringFunc(in, s.addr)
	if s.host != "" {
		out = strings.ReplaceAll(out, s.host, "mailflare.example.com")
	}
	return out
}

func (s *scrubber) addr(a string) string {
	k := strings.ToLower(a)
	if p, ok := s.addrs[k]; ok {
		return p
	}
	p := fmt.Sprintf("user%d@example.com", len(s.addrs)+1)
	s.addrs[k] = p
	return p
}

func (s *scrubber) person(email string) string {
	k := strings.ToLower(email)
	if p, ok := s.names[k]; ok {
		return p
	}
	p := fmt.Sprintf("Person %d", len(s.names)+1)
	s.names[k] = p
	return p
}

func (s *scrubber) mid(id string) string {
	if p, ok := s.msgID[id]; ok {
		return p
	}
	p := fmt.Sprintf("msg%d@example.invalid", len(s.msgID)+1)
	s.msgID[id] = p
	return p
}
