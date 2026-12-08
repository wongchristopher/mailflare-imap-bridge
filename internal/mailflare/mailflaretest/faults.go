package mailflaretest

import (
	"encoding/json"
	"net/http"
	"slices"
	"sync"
)

// Fault injection. Every fault is off until a test adds one with Inject, and each one
// strikes a deterministic request: the Nth request (counted from when the fault was
// added) that carries Op. Faults never sleep: a test that needs to act while a request
// is in flight puts a Gate on it and releases the gate itself.

// Phase says when a fault strikes relative to what the request does in Mailflare.
type Phase int

const (
	// BeforeCommit: the request fails before Mailflare acts on it.
	BeforeCommit Phase = iota
	// AfterCommit: Mailflare acts on it (the change is made, the change log moves), then
	// the answer is lost, garbled or held: the ambiguous case.
	AfterCommit
)

// Fault is one injected failure. Unset fields do nothing.
type Fault struct {
	// Op is a JMAP method name ("Email/get", "EmailSubmission/set", ...), or "session",
	// "upload" or "download" for those endpoints. "" matches every request. A request
	// with several method calls matches if any of them does.
	Op string
	// Nth is the first matching request to strike, 1-based (0 means 1).
	Nth int
	// Times is how many requests to strike from the Nth on (0 means 1; -1: every one,
	// until the fault is removed).
	Times int
	Phase Phase

	Status     int    // answer this HTTP status (401, 403, 429, 500, 503, ...)
	RetryAfter string // Retry-After header for Status
	Drop       bool   // close the connection without answering (network failure)
	Hang       bool   // never answer; the request ends when the client gives up
	Body       string // answer 200 with this body instead of the real one (malformed responses)
	// Mutate edits the result of each matching method call before it is sent
	// (incomplete or inconsistent responses). Only for JMAP API requests, AfterCommit.
	Mutate func(method string, result map[string]any)
	// Gate holds the request until the gate is released (before acting on it, or after
	// with AfterCommit), then any other effect of the fault applies.
	Gate *Gate
}

// Injected is a fault that was added; it reports how often it struck.
type Injected struct {
	f      Fault
	s      *Server
	seen   int
	struck int
}

// Struck returns how many requests the fault has hit so far.
func (i *Injected) Struck() int {
	i.s.faultMu.Lock()
	defer i.s.faultMu.Unlock()
	return i.struck
}

// Remove takes the fault out; requests already held at its gate stay held until released.
func (i *Injected) Remove() {
	i.s.faultMu.Lock()
	defer i.s.faultMu.Unlock()
	i.s.faults = slices.DeleteFunc(i.s.faults, func(x *Injected) bool { return x == i })
}

// Inject adds a fault. It is safe to call while requests are being served.
func (s *Server) Inject(f Fault) *Injected {
	s.faultMu.Lock()
	defer s.faultMu.Unlock()
	i := &Injected{f: f, s: s}
	s.faults = append(s.faults, i)
	if f.Gate != nil {
		s.gates = append(s.gates, f.Gate)
	}
	return i
}

// ClearFaults removes every fault and releases every gate.
func (s *Server) ClearFaults() {
	s.faultMu.Lock()
	gates := s.gates
	s.faults, s.gates = nil, nil
	s.faultMu.Unlock()
	for _, g := range gates {
		g.Release()
	}
}

// Close releases held requests and stops the server.
func (s *Server) Close() {
	s.ClearFaults()
	s.Server.CloseClientConnections()
	s.Server.Close()
}

// Gate holds requests until released. Reached is closed when the first request arrives.
type Gate struct {
	reachedOnce, releaseOnce sync.Once
	reached, release         chan struct{}
	mu                       sync.Mutex
	arrived                  int
}

func NewGate() *Gate { return &Gate{reached: make(chan struct{}), release: make(chan struct{})} }

// Reached is closed once a request is held at the gate.
func (g *Gate) Reached() <-chan struct{} { return g.reached }

// Arrived returns how many requests have reached the gate.
func (g *Gate) Arrived() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.arrived
}

// Release lets every held request (and every later one) through.
func (g *Gate) Release() { g.releaseOnce.Do(func() { close(g.release) }) }

func (g *Gate) wait(r *http.Request) bool {
	g.mu.Lock()
	g.arrived++
	g.mu.Unlock()
	g.reachedOnce.Do(func() { close(g.reached) })
	select {
	case <-g.release:
		return true
	case <-r.Context().Done():
		return false
	}
}

// match finds the fault that strikes a request carrying ops (counting it for every
// fault it matches).
func (s *Server) match(ops []string) *Injected {
	s.faultMu.Lock()
	defer s.faultMu.Unlock()
	var hit *Injected
	for _, i := range s.faults {
		if i.f.Op != "" && !slices.Contains(ops, i.f.Op) {
			continue
		}
		i.seen++
		first := max(i.f.Nth, 1)
		times := i.f.Times
		if times == 0 {
			times = 1
		}
		if hit == nil && i.seen >= first && (times < 0 || i.struck < times) {
			i.struck++
			hit = i
		}
	}
	return hit
}

// before applies a BeforeCommit fault. It returns the fault to apply after the request
// ran (nil if none), and false if the request was answered here and must stop.
func (s *Server) before(w http.ResponseWriter, r *http.Request, ops []string) (*Injected, bool) {
	inj := s.match(ops)
	if inj == nil {
		return nil, true
	}
	if inj.f.Phase == AfterCommit {
		return inj, true
	}
	if inj.f.Gate != nil && !inj.f.Gate.wait(r) {
		return nil, false
	}
	if strike(w, r, inj.f) {
		return nil, false
	}
	return nil, true // only a gate: carry on normally
}

// after writes the answer of a request that ran: JSON v, or raw bytes, unless an
// AfterCommit fault replaces it.
func (s *Server) after(w http.ResponseWriter, r *http.Request, inj *Injected, v any, raw []byte) {
	if inj != nil {
		if inj.f.Gate != nil && !inj.f.Gate.wait(r) {
			return
		}
		if strike(w, r, inj.f) {
			return
		}
	}
	if raw != nil {
		w.Header().Set("Content-Type", "message/rfc822")
		w.Write(raw)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// strike applies a fault's effect on the answer and reports whether it answered.
func strike(w http.ResponseWriter, r *http.Request, f Fault) bool {
	switch {
	case f.Drop:
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				conn.Close()
				return true
			}
		}
		panic(http.ErrAbortHandler) // HTTP/2 or no hijack: abort the stream
	case f.Hang:
		<-r.Context().Done()
		return true
	case f.Status != 0:
		if f.RetryAfter != "" {
			w.Header().Set("Retry-After", f.RetryAfter)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(f.Status)
		body := f.Body
		if body == "" {
			body = `{"type":"injected","status":` + jsonInt(f.Status) + `}`
		}
		w.Write([]byte(body))
		return true
	case f.Body != "":
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(f.Body))
		return true
	}
	return false
}

func jsonInt(n int) string { b, _ := json.Marshal(n); return string(b) }

// --- more test controls ---

// Pin makes Email/set refuse to update or destroy these emails ("forbidden"), while the
// other emails of the same request go through: a partial batch failure.
func (s *Server) Pin(ids ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		s.pinned[id] = true
	}
}

func (s *Server) Unpin(ids ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		delete(s.pinned, id)
	}
}

// DownloadCount returns how many blob downloads were served (all, or of the given email).
func (s *Server) DownloadCount(id ...string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(id) == 0 {
		return s.Downloads
	}
	return s.downloads[id[0]]
}

// EmailCount returns how many emails exist (in every mailbox).
func (s *Server) EmailCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.emails)
}

// Suppress makes Mailflare refuse to send to these addresses (the whole submission
// fails, as Mailflare's suppression list does).
func (s *Server) Suppress(addrs ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.SuppressedRcpt == nil {
		s.SuppressedRcpt = map[string]bool{}
	}
	for _, a := range addrs {
		s.SuppressedRcpt[a] = true
	}
}
