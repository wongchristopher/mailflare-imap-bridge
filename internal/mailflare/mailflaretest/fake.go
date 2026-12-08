// Package mailflaretest is an in-memory JMAP server shaped like Mailflare, for tests: one JMAP account; each address a top-level mailbox
// "Name <addr>" with role children; one mailbox per email; only $seen/$flagged
// writable; states "c1:<seq>:fp" with a change log, paged with hasMoreChanges, and
// cannotCalculateChanges below a prunable floor; Mailbox/changes lists every mailbox.
package mailflaretest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

const AccountID = "acct1"

type Email struct {
	ID         string
	Mailbox    string
	Seen       bool
	Flagged    bool
	ReceivedAt time.Time
	Raw        []byte
}

type Mailbox struct {
	ID, Name, Role, ParentID string
}

type change struct {
	seq     int
	kind    string // "email" or "mailbox"
	id      string
	destroy bool
}

// Server is the fake. Lock-free helpers (Deliver, Move, ...) mutate it as Mailflare's
// web UI or inbound mail would.
type Server struct {
	*httptest.Server
	Password string

	mu        sync.Mutex
	mailboxes []Mailbox
	emails    map[string]*Email
	blobs     map[string][]byte
	nextBlob  int
	nextFold  int
	created   map[string]int // email id -> seq it was created at
	log       []change
	seq       int
	floor     int
	nextID    int
	Calls     map[string]int // JMAP method -> count of executed calls
	Downloads int
	// FailNext makes the next N API requests return HTTP 503.
	FailNext int
	// SuppressedRcpt lists addresses Mailflare refuses to send to.
	SuppressedRcpt map[string]bool

	subs      []Submission
	scoped    map[string][]string // extra app passwords -> the address roots they reach
	pinned    map[string]bool     // email ids Email/set refuses to touch (partial batch failures)
	downloads map[string]int      // email id -> downloads

	faultMu sync.Mutex // guards faults (taken without mu: a gated request must not block the fake)
	faults  []*Injected
	gates   []*Gate
}

// Submission is one message sent through EmailSubmission/set.
type Submission struct {
	From        string
	To, Cc, Bcc []string
	Original    []byte // what the client uploaded
	SentID      string // the email in Sent
}

// New starts a fake with one address per entry of addrs ("Name <addr>"), each with
// the six system folders. Mailbox IDs: "<n>" for roots, "<n>-inbox" etc. for folders.
func New(password string, addrs ...string) *Server {
	s := &Server{Password: password, emails: map[string]*Email{}, blobs: map[string][]byte{}, created: map[string]int{}, Calls: map[string]int{},
		scoped: map[string][]string{}, pinned: map[string]bool{}, downloads: map[string]int{}}
	for i, a := range addrs {
		root := strconv.Itoa(i + 1)
		s.mailboxes = append(s.mailboxes, Mailbox{ID: root, Name: a})
		for _, r := range []string{"inbox", "drafts", "sent", "archive", "junk", "trash"} {
			name := map[string]string{"inbox": "Inbox", "drafts": "Drafts", "sent": "Sent", "archive": "Archive", "junk": "Spam", "trash": "Trash"}[r]
			s.mailboxes = append(s.mailboxes, Mailbox{ID: root + "-" + r, Name: name, Role: r, ParentID: root})
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/jmap", s.auth(s.sessionHandler))
	mux.HandleFunc("POST /jmap/api", s.auth(s.api))
	mux.HandleFunc("POST /jmap/upload/{acct}", s.auth(s.upload))
	mux.HandleFunc("GET /jmap/download/{acct}/{blob}/{name}", s.auth(s.download))
	s.Server = httptest.NewTLSServer(mux)
	return s
}

type scopeKey struct{}

// scope is the set of address roots a request's app password reaches; nil: all of them.
type scope map[string]bool

func (sc scope) has(root string) bool { return sc == nil || sc[root] }

func scopeOf(r *http.Request) scope { sc, _ := r.Context().Value(scopeKey{}).(scope); return sc }

type injKey struct{}

// endpointOp names the non-API endpoints for fault matching ("" for the JMAP API, whose
// method names are only known after reading the body).
func endpointOp(r *http.Request) string {
	switch {
	case r.URL.Path == "/.well-known/jmap":
		return "session"
	case strings.HasPrefix(r.URL.Path, "/jmap/upload/"):
		return "upload"
	case strings.HasPrefix(r.URL.Path, "/jmap/download/"):
		return "download"
	}
	return ""
}

func injOf(r *http.Request) *Injected { i, _ := r.Context().Value(injKey{}).(*Injected); return i }

func (s *Server) auth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Endpoint faults strike before the password is checked, as a network or
		// Mailflare failure would: a wrong password can be held or failed too.
		if op := endpointOp(r); op != "" {
			inj, ok := s.before(w, r, []string{op})
			if !ok {
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), injKey{}, inj))
		}
		_, p, ok := r.BasicAuth()
		s.mu.Lock()
		var sc scope
		valid := ok && p == s.Password && p != ""
		if roots, isScoped := s.scoped[p]; ok && !valid && isScoped {
			valid, sc = true, scope{}
			for _, root := range roots {
				sc[root] = true
			}
		}
		s.mu.Unlock()
		if !valid {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), scopeKey{}, sc)))
	}
}

// SetPassword replaces the main app password (it reaches every address). The old one
// stops working at once, as when Mailflare deletes app passwords.
func (s *Server) SetPassword(p string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Password = p
}

// AddPassword adds an app password that reaches only the given address roots ("1", "2", ...).
func (s *Server) AddPassword(p string, roots ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scoped[p] = roots
}

// RevokeAll deletes every app password, as Mailflare does when the account password or
// 2FA changes.
func (s *Server) RevokeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Password = ""
	s.scoped = map[string][]string{}
}

func (s *Server) sessionHandler(w http.ResponseWriter, r *http.Request) {
	inj := injOf(r)
	resp := map[string]any{
		"capabilities":    map[string]any{"urn:ietf:params:jmap:core": map[string]any{"maxObjectsInGet": 200}},
		"accounts":        map[string]any{AccountID: map[string]any{"name": "fake", "isPersonal": true}},
		"primaryAccounts": map[string]string{"urn:ietf:params:jmap:mail": AccountID},
		"username":        "fake",
		"apiUrl":          "/jmap/api",
		"downloadUrl":     "/jmap/download/{accountId}/{blobId}/{name}?type={type}",
		"uploadUrl":       "/jmap/upload/{accountId}",
		"eventSourceUrl":  "/jmap/eventsource",
		"state":           "s1",
	}
	s.after(w, r, inj, resp, nil)
}

func (s *Server) download(w http.ResponseWriter, r *http.Request) {
	inj := injOf(r)
	s.mu.Lock()
	s.Downloads++
	id := strings.TrimPrefix(r.PathValue("blob"), "b-")
	e, found := s.emails[id]
	if found && !scopeOf(r).has(s.rootOf(e.Mailbox)) {
		found = false
	}
	var raw []byte
	if found {
		s.downloads[id]++
		raw = slices.Clone(e.Raw)
	}
	s.mu.Unlock()
	if !found {
		http.NotFound(w, r)
		return
	}
	s.after(w, r, inj, nil, raw)
}

// MaxUpload is Mailflare's maxSizeUpload.
const MaxUpload = 10 << 20

func (s *Server) upload(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	inj := injOf(r)
	if len(body) > MaxUpload {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		io.WriteString(w, `{"type":"urn:ietf:params:jmap:error:limit","limit":"maxSizeUpload","status":413}`)
		return
	}
	s.mu.Lock()
	s.nextBlob++
	id := fmt.Sprintf("up%d", s.nextBlob)
	s.blobs[id] = body
	s.mu.Unlock()
	s.after(w, r, inj, map[string]any{"accountId": AccountID, "blobId": id, "type": r.Header.Get("Content-Type"), "size": len(body)}, nil)
}

func (s *Server) state() string { return fmt.Sprintf("c1:%d:fp", s.seq) }

func (s *Server) logChange(kind, id string, destroy bool) {
	s.seq++
	s.log = append(s.log, change{s.seq, kind, id, destroy})
}

// --- mutations, as Mailflare's web UI or inbound mail would make them ---

// Deliver adds a message to a mailbox and returns its email ID.
func (s *Server) Deliver(mailbox string, raw []byte) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	id := fmt.Sprintf("e%d", s.nextID)
	s.emails[id] = &Email{ID: id, Mailbox: mailbox, ReceivedAt: time.Date(2026, 1, 1, 0, 0, s.nextID, 0, time.UTC), Raw: raw}
	s.logChange("email", id, false)
	s.created[id] = s.seq
	return id
}

func (s *Server) Move(id, mailbox string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.emails[id].Mailbox = mailbox
	s.logChange("email", id, false)
	s.logChange("mailbox", mailbox, false)
}

func (s *Server) SetFlags(id string, seen, flagged bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.emails[id]
	e.Seen, e.Flagged = seen, flagged
	s.logChange("email", id, false)
}

func (s *Server) Destroy(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.emails, id)
	s.logChange("email", id, true)
}

// AddFolder creates a user folder under an address root.
func (s *Server) AddFolder(id, name, parent string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mailboxes = append(s.mailboxes, Mailbox{ID: id, Name: name, ParentID: parent})
	s.logChange("mailbox", id, false)
}

func (s *Server) RenameFolder(id, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.mailboxes {
		if s.mailboxes[i].ID == id {
			s.mailboxes[i].Name = name
		}
	}
	s.logChange("mailbox", id, false)
}

func (s *Server) DeleteFolder(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mailboxes = slices.DeleteFunc(s.mailboxes, func(m Mailbox) bool { return m.ID == id })
	s.logChange("mailbox", id, true)
}

// Prune drops the change log so older states answer cannotCalculateChanges.
func (s *Server) Prune() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.floor = s.seq
	s.log = nil
}

// EmailIDs lists the email IDs currently in a mailbox, sorted.
func (s *Server) EmailIDs(mailbox string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for id, e := range s.emails {
		if e.Mailbox == mailbox {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// Mailboxes returns a copy of the mailbox list.
func (s *Server) Mailboxes() []Mailbox {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.mailboxes)
}

// Email returns a copy of an email's current state.
func (s *Server) Email(id string) (Email, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.emails[id]
	if !ok {
		return Email{}, false
	}
	return *e, true
}

func (s *Server) CallCount(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Calls[method]
}

// --- JMAP API ---

func (s *Server) api(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MethodCalls [][3]json.RawMessage `json:"methodCalls"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	var ops []string
	for _, c := range req.MethodCalls {
		var name string
		json.Unmarshal(c[0], &name)
		ops = append(ops, name)
	}
	s.mu.Lock()
	if s.FailNext > 0 {
		s.FailNext--
		s.mu.Unlock()
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	s.mu.Unlock()
	inj, ok := s.before(w, r, ops)
	if !ok {
		return
	}
	sc := scopeOf(r)
	s.mu.Lock()
	var out [][3]any
	var results []map[string]any
	for i, c := range req.MethodCalls {
		var id string
		json.Unmarshal(c[2], &id)
		var args map[string]any
		json.Unmarshal(c[1], &args)
		s.Calls[ops[i]]++
		res, err := s.method(ops[i], args, sc)
		if err != "" {
			out = append(out, [3]any{"error", map[string]string{"type": err}, id})
			results = append(results, nil)
			continue
		}
		m, _ := res.(map[string]any)
		results = append(results, m)
		out = append(out, [3]any{ops[i], res, id})
	}
	s.mu.Unlock()
	if inj != nil && inj.f.Mutate != nil {
		for i, m := range results {
			if m != nil && (inj.f.Op == "" || inj.f.Op == ops[i]) {
				inj.f.Mutate(ops[i], m)
			}
		}
	}
	s.after(w, r, inj, map[string]any{"methodResponses": out, "sessionState": "s1"}, nil)
}

func (s *Server) method(name string, a map[string]any, sc scope) (any, string) {
	switch name {
	case "Mailbox/get":
		var list []map[string]any
		var want []string // ids asked for, nil for all
		if ids, ok := a["ids"].([]any); ok {
			if len(ids) > 200 { // the session's maxObjectsInGet
				return nil, "requestTooLarge"
			}
			for _, id := range ids {
				want = append(want, id.(string))
			}
		}
		found := map[string]bool{}
		for _, m := range s.mailboxes {
			if !sc.has(s.rootOf(m.ID)) || (want != nil && !slices.Contains(want, m.ID)) {
				continue
			}
			found[m.ID] = true
			mb := map[string]any{"id": m.ID, "name": m.Name, "parentId": nil, "role": nil, "totalEmails": 0, "unreadEmails": 0}
			if m.ParentID != "" {
				mb["parentId"] = m.ParentID
			}
			if m.Role != "" {
				mb["role"] = m.Role
			}
			list = append(list, mb)
		}
		notFound := []string{}
		for _, id := range want {
			if !found[id] {
				notFound = append(notFound, id)
			}
		}
		return map[string]any{"accountId": AccountID, "state": s.state(), "list": list, "notFound": notFound}, ""
	case "Email/query":
		filter, _ := a["filter"].(map[string]any)
		mbox, _ := filter["inMailbox"].(string)
		var ids []string
		for _, e := range s.emails {
			if e.Mailbox == mbox && sc.has(s.rootOf(mbox)) {
				ids = append(ids, e.ID)
			}
		}
		sort.Slice(ids, func(i, j int) bool { return s.emails[ids[i]].ReceivedAt.After(s.emails[ids[j]].ReceivedAt) })
		pos, limit := num(a["position"], 0), num(a["limit"], 100)
		total := len(ids)
		ids = ids[min(pos, len(ids)):min(pos+limit, len(ids))]
		return map[string]any{"accountId": AccountID, "queryState": s.state(), "ids": ids, "position": pos, "total": total}, ""
	case "Email/get":
		var list []map[string]any
		notFound := []string{}
		for _, raw := range a["ids"].([]any) {
			id := raw.(string)
			e, ok := s.emails[id]
			if !ok || !sc.has(s.rootOf(e.Mailbox)) {
				notFound = append(notFound, id)
				continue
			}
			kw := map[string]bool{}
			if e.Seen {
				kw["$seen"] = true
			}
			if e.Flagged {
				kw["$flagged"] = true
			}
			list = append(list, map[string]any{"id": id, "blobId": "b-" + id, "mailboxIds": map[string]bool{e.Mailbox: true},
				"keywords": kw, "receivedAt": e.ReceivedAt, "size": len(e.Raw)})
		}
		// Mailflare returns Email/get results out of request order .
		slices.Reverse(list)
		return map[string]any{"accountId": AccountID, "state": s.state(), "list": list, "notFound": notFound}, ""
	case "Email/changes", "Mailbox/changes":
		since, ok := parseState(a["sinceState"])
		if !ok || since < s.floor || since > s.seq {
			return nil, "cannotCalculateChanges"
		}
		kind := "email"
		if name == "Mailbox/changes" {
			kind = "mailbox"
		}
		max := num(a["maxChanges"], 1000)
		var rows []change
		for _, c := range s.log {
			if c.seq > since && (c.kind == kind || kind == "mailbox") {
				rows = append(rows, c)
			}
		}
		hasMore := len(rows) > max
		if hasMore {
			rows = rows[:max]
		}
		newSeq := s.seq
		if hasMore {
			newSeq = rows[len(rows)-1].seq
		}
		created, updated, destroyed := []string{}, []string{}, []string{}
		if kind == "mailbox" {
			if len(rows) > 0 { // Mailflare lists every mailbox as updated
				for _, m := range s.mailboxes {
					updated = append(updated, m.ID)
				}
			}
		} else {
			seen := map[string]bool{}
			for _, c := range rows {
				if seen[c.id] {
					continue
				}
				seen[c.id] = true
				_, exists := s.emails[c.id]
				switch {
				case !exists && s.created[c.id] > since:
					// created and destroyed within the window: omit
				case !exists:
					destroyed = append(destroyed, c.id)
				case s.created[c.id] > since:
					created = append(created, c.id)
				default:
					updated = append(updated, c.id)
				}
			}
		}
		return map[string]any{"accountId": AccountID, "oldState": a["sinceState"], "newState": fmt.Sprintf("c1:%d:fp", newSeq),
			"hasMoreChanges": hasMore, "created": created, "updated": updated, "destroyed": destroyed}, ""
	case "Email/set":
		return s.emailSet(a, sc), ""
	case "Email/import":
		return s.emailImport(a, sc), ""
	case "Mailbox/set":
		return s.mailboxSet(a, sc), ""
	case "Identity/get":
		var list []map[string]any
		for _, m := range s.mailboxes {
			if m.ParentID == "" && sc.has(m.ID) {
				list = append(list, map[string]any{"id": "ident-" + m.ID, "email": addrOf(m.Name), "name": m.Name})
			}
		}
		return map[string]any{"accountId": AccountID, "state": "identities", "list": list, "notFound": []string{}}, ""
	case "EmailSubmission/set":
		return s.submissionSet(a, sc), ""
	}
	return nil, "unknownMethod"
}

func parseState(v any) (int, bool) {
	str, _ := v.(string)
	parts := strings.Split(str, ":")
	if len(parts) != 3 || parts[0] != "c1" {
		return 0, false
	}
	n, err := strconv.Atoi(parts[1])
	return n, err == nil
}

func num(v any, def int) int {
	if f, ok := v.(float64); ok {
		return int(f)
	}
	return def
}

func (s *Server) mailbox(id string) (Mailbox, bool) {
	for _, m := range s.mailboxes {
		if m.ID == id {
			return m, true
		}
	}
	return Mailbox{}, false
}

// rootOf returns the address root a mailbox belongs to.
func (s *Server) rootOf(id string) string {
	m, ok := s.mailbox(id)
	if !ok {
		return ""
	}
	if m.ParentID == "" {
		return m.ID
	}
	return m.ParentID
}

func (s *Server) trashOf(root string) string { return root + "-trash" }

func setErr(typ, desc string) map[string]string {
	return map[string]string{"type": typ, "description": desc}
}

// emailSet implements Email/set update (keywords, mailboxIds) and destroy with
// Mailflare's rules (see mailflare src/lib/jmap/emails.ts).
func (s *Server) emailSet(a map[string]any, sc scope) any {
	updated, notUpdated := map[string]any{}, map[string]any{}
	upd, _ := a["update"].(map[string]any)
	for id, p := range upd {
		e, ok := s.emails[id]
		if !ok || !sc.has(s.rootOf(e.Mailbox)) {
			notUpdated[id] = setErr("notFound", "")
			continue
		}
		if s.pinned[id] {
			notUpdated[id] = setErr("forbidden", "pinned by the test")
			continue
		}
		patch := p.(map[string]any)
		if mb, ok := patch["mailboxIds"].(map[string]any); ok {
			var targets []string
			for t, on := range mb {
				if on == true {
					targets = append(targets, t)
				}
			}
			if len(targets) != 1 {
				notUpdated[id] = setErr("invalidProperties", "A message belongs to exactly one mailbox")
				continue
			}
			target, ok := s.mailbox(targets[0])
			switch {
			case !ok:
				notUpdated[id] = setErr("invalidProperties", "Unknown mailbox")
				continue
			case s.rootOf(target.ID) != s.rootOf(e.Mailbox):
				notUpdated[id] = setErr("invalidProperties", "Messages cannot move between accounts' mailboxes")
				continue
			case target.ParentID == "":
				notUpdated[id] = setErr("invalidProperties", "Choose a folder or system mailbox")
				continue
			case target.Role == "sent" || target.Role == "drafts":
				notUpdated[id] = setErr("invalidProperties", "Received mail cannot be moved to Sent or Drafts")
				continue
			}
			e.Mailbox = target.ID
		}
		for k, v := range patch {
			on := v == true
			switch k {
			case "keywords/$seen":
				e.Seen = on
			case "keywords/$flagged":
				e.Flagged = on
			}
		}
		s.logChange("email", id, false)
		if _, moved := patch["mailboxIds"]; moved {
			s.logChange("mailbox", e.Mailbox, false)
		}
		updated[id] = nil
	}
	destroyed, notDestroyed := []string{}, map[string]any{}
	ids, _ := a["destroy"].([]any)
	for _, raw := range ids {
		id := raw.(string)
		e, ok := s.emails[id]
		if !ok || !sc.has(s.rootOf(e.Mailbox)) {
			notDestroyed[id] = setErr("notFound", "")
			continue
		}
		if s.pinned[id] {
			notDestroyed[id] = setErr("forbidden", "pinned by the test")
			continue
		}
		m, _ := s.mailbox(e.Mailbox)
		if m.Role == "trash" || m.Role == "drafts" {
			delete(s.emails, id)
			s.logChange("email", id, true)
		} else {
			e.Mailbox = s.trashOf(s.rootOf(e.Mailbox))
			s.logChange("email", id, false)
		}
		destroyed = append(destroyed, id)
	}
	return map[string]any{"accountId": AccountID, "newState": s.state(), "updated": updated, "notUpdated": notUpdated,
		"destroyed": destroyed, "notDestroyed": notDestroyed}
}

// emailImport accepts an uploaded blob into a Drafts folder only.
func (s *Server) emailImport(a map[string]any, sc scope) any {
	created, notCreated := map[string]any{}, map[string]any{}
	emails, _ := a["emails"].(map[string]any)
	for cid, v := range emails {
		spec := v.(map[string]any)
		blob, ok := s.blobs[fmt.Sprint(spec["blobId"])]
		if !ok {
			notCreated[cid] = setErr("blobNotFound", "")
			continue
		}
		var target Mailbox
		for id, on := range spec["mailboxIds"].(map[string]any) {
			if on == true {
				target, _ = s.mailbox(id)
			}
		}
		if target.Role != "drafts" || !sc.has(target.ParentID) {
			notCreated[cid] = setErr("invalidProperties", "Mail can only be imported into Drafts")
			continue
		}
		s.nextID++
		id := fmt.Sprintf("e%d", s.nextID)
		kw, _ := spec["keywords"].(map[string]any)
		s.emails[id] = &Email{ID: id, Mailbox: target.ID, Seen: kw["$seen"] == true, ReceivedAt: time.Date(2026, 1, 1, 0, 0, s.nextID, 0, time.UTC), Raw: blob}
		s.logChange("email", id, false)
		s.created[id] = s.seq
		created[cid] = map[string]any{"id": id, "blobId": "b-" + id, "size": len(blob)}
	}
	return map[string]any{"accountId": AccountID, "newState": s.state(), "created": created, "notCreated": notCreated}
}

// mailboxSet implements folder create/rename/destroy: folders live directly under
// an address, names are unique per address and at most 80 chars, system mailboxes
// are fixed, and a non-empty folder can't be destroyed.
func (s *Server) mailboxSet(a map[string]any, sc scope) any {
	created, notCreated := map[string]any{}, map[string]any{}
	creates, _ := a["create"].(map[string]any)
	for cid, v := range creates {
		spec := v.(map[string]any)
		parent, _ := spec["parentId"].(string)
		name, _ := spec["name"].(string)
		name = strings.TrimSpace(name)
		if p, ok := s.mailbox(parent); !ok || p.ParentID != "" || !sc.has(parent) {
			notCreated[cid] = setErr("invalidProperties", "Folders live directly under a mailbox")
			continue
		}
		if name == "" || len(utf16.Encode([]rune(name))) > 80 { // JavaScript length
			notCreated[cid] = setErr("invalidProperties", "bad name")
			continue
		}
		dup := false
		for _, m := range s.mailboxes {
			if m.ParentID == parent && m.Name == name && m.Role == "" { // unique index (mailbox_id, name): exact case
				dup = true
			}
		}
		if dup {
			notCreated[cid] = setErr("invalidProperties", "A folder with that name already exists")
			continue
		}
		s.nextFold++
		id := fmt.Sprintf("f%d", s.nextFold)
		s.mailboxes = append(s.mailboxes, Mailbox{ID: id, Name: name, ParentID: parent})
		s.logChange("mailbox", id, false)
		created[cid] = map[string]any{"id": id}
	}
	updated, notUpdated := map[string]any{}, map[string]any{}
	upd, _ := a["update"].(map[string]any)
	for id, p := range upd {
		m, ok := s.mailbox(id)
		switch {
		case !ok || !sc.has(s.rootOf(id)):
			notUpdated[id] = setErr("notFound", "")
			continue
		case m.Role != "" || m.ParentID == "":
			notUpdated[id] = setErr("forbidden", "System mailboxes cannot be changed")
			continue
		}
		name, _ := p.(map[string]any)["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" || len(utf16.Encode([]rune(name))) > 80 { // JavaScript length
			notUpdated[id] = setErr("invalidProperties", "bad name")
			continue
		}
		for i := range s.mailboxes {
			if s.mailboxes[i].ID == id {
				s.mailboxes[i].Name = name
			}
		}
		s.logChange("mailbox", id, false)
		updated[id] = nil
	}
	destroyed, notDestroyed := []string{}, map[string]any{}
	ids, _ := a["destroy"].([]any)
	for _, raw := range ids {
		id := raw.(string)
		m, ok := s.mailbox(id)
		switch {
		case !ok || !sc.has(s.rootOf(id)):
			notDestroyed[id] = setErr("notFound", "")
			continue
		case m.Role != "" || m.ParentID == "":
			notDestroyed[id] = setErr("forbidden", "")
			continue
		}
		inUse := false
		for _, e := range s.emails {
			if e.Mailbox == id {
				inUse = true
			}
		}
		if inUse {
			notDestroyed[id] = setErr("mailboxHasEmail", "")
			continue
		}
		s.mailboxes = slices.DeleteFunc(s.mailboxes, func(x Mailbox) bool { return x.ID == id })
		s.logChange("mailbox", id, true)
		destroyed = append(destroyed, id)
	}
	return map[string]any{"accountId": AccountID, "newState": s.state(), "created": created, "notCreated": notCreated,
		"updated": updated, "notUpdated": notUpdated, "destroyed": destroyed, "notDestroyed": notDestroyed}
}

func addrOf(name string) string {
	if a, err := mail.ParseAddress(name); err == nil {
		return strings.ToLower(a.Address)
	}
	return strings.ToLower(name)
}

func addrList(h mail.Header, key string) []string {
	list, err := mail.ParseAddressList(h.Get(key))
	if err != nil {
		return nil
	}
	var out []string
	for _, a := range list {
		out = append(out, strings.ToLower(a.Address))
	}
	return out
}

// submissionSet sends a draft the way Mailflare does: it rebuilds the message from
// the parsed fields (here: a text-only copy with a new Message-ID, attachments
// lost), ignores any envelope, sends as the identity's address, removes the draft,
// files the rebuild in Sent and delivers it to addresses hosted here.
func (s *Server) submissionSet(a map[string]any, sc scope) any {
	created, notCreated := map[string]any{}, map[string]any{}
	creates, _ := a["create"].(map[string]any)
	for cid, v := range creates {
		spec := v.(map[string]any)
		root := strings.TrimPrefix(fmt.Sprint(spec["identityId"]), "ident-")
		rootBox, ok := s.mailbox(root)
		draft, haveDraft := s.emails[fmt.Sprint(spec["emailId"])]
		if !ok || rootBox.ParentID != "" || !sc.has(root) {
			notCreated[cid] = map[string]any{"type": "invalidProperties", "properties": []string{"identityId"}}
			continue
		}
		if !haveDraft {
			notCreated[cid] = setErr("invalidProperties", "Not a draft of this account")
			continue
		}
		if dm, _ := s.mailbox(draft.Mailbox); dm.Role != "drafts" || s.rootOf(draft.Mailbox) != root {
			notCreated[cid] = setErr("invalidProperties", "Not a draft of this account")
			continue
		}
		msg, err := mail.ReadMessage(strings.NewReader(string(draft.Raw)))
		if err != nil {
			notCreated[cid] = setErr("forbidden", "Send failed")
			continue
		}
		sub := Submission{From: addrOf(rootBox.Name), To: addrList(msg.Header, "To"), Cc: addrList(msg.Header, "Cc"), Bcc: addrList(msg.Header, "Bcc"), Original: draft.Raw}
		suppressed := ""
		for _, r := range append(append(slices.Clone(sub.To), sub.Cc...), sub.Bcc...) {
			if s.SuppressedRcpt[r] {
				suppressed = r
			}
		}
		if suppressed != "" {
			notCreated[cid] = setErr("forbidden", "Recipient "+suppressed+" is suppressed")
			continue
		}
		body, _ := io.ReadAll(msg.Body)
		s.nextID++
		rebuilt := fmt.Appendf(nil, "From: %s\r\nTo: %s\r\nSubject: %s\r\nMessage-ID: <cf-%d@fake.mailflare>\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>%s</p>\r\n",
			sub.From, strings.Join(sub.To, ", "), msg.Header.Get("Subject"), s.nextID, strings.TrimSpace(string(body)))
		sentID := fmt.Sprintf("e%d", s.nextID)
		s.emails[sentID] = &Email{ID: sentID, Mailbox: root + "-sent", Seen: true, ReceivedAt: time.Date(2026, 1, 1, 0, 0, s.nextID, 0, time.UTC), Raw: rebuilt}
		s.logChange("email", sentID, false)
		s.created[sentID] = s.seq
		delete(s.emails, draft.ID)
		s.logChange("email", draft.ID, true)
		sub.SentID = sentID
		s.subs = append(s.subs, sub)
		for _, r := range append(append(slices.Clone(sub.To), sub.Cc...), sub.Bcc...) {
			for _, m := range s.mailboxes {
				if m.ParentID == "" && addrOf(m.Name) == r {
					s.nextID++
					id := fmt.Sprintf("e%d", s.nextID)
					s.emails[id] = &Email{ID: id, Mailbox: m.ID + "-inbox", ReceivedAt: time.Date(2026, 1, 1, 0, 0, s.nextID, 0, time.UTC), Raw: rebuilt}
					s.logChange("email", id, false)
					s.created[id] = s.seq
				}
			}
		}
		created[cid] = map[string]any{"id": sentID, "emailId": sentID, "identityId": spec["identityId"], "envelope": nil, "undoStatus": "final"}
	}
	return map[string]any{"accountId": AccountID, "newState": s.state(), "created": created, "notCreated": notCreated, "updated": map[string]any{}, "destroyed": []string{}}
}

// Submissions returns what was sent through EmailSubmission/set.
func (s *Server) Submissions() []Submission {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.subs)
}
