package mailflare

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"mailflare-imap-bridge/internal/jmap"
)

// ErrCannotCalculateChanges means Mailflare no longer has the change log back to the
// given state: the caller must resync by listing everything.
var ErrCannotCalculateChanges = errors.New("mailflare: cannot calculate changes")

// Limits from Mailflare's session: maxObjectsInGet 200, query pages.
const (
	getBatch   = 200
	queryPage  = 200
	maxChanges = 500
)

var using = []string{jmap.CapCore, jmap.CapMail}

// emailProps are the Email properties the bridge needs to place a message in IMAP.
var emailProps = []string{"id", "blobId", "mailboxIds", "keywords", "receivedAt"}

// Store is one Mailflare address, reached with one app password. JMAP state strings
// and Email/changes are account-wide (they include the key's other addresses); the
// caller filters by folder with InScope.
type Store struct {
	c         *jmap.Client
	accountID string
	address   string
	rootID    string
}

// Open checks that password reaches address: the JMAP session must
// have exactly one account and a top-level mailbox for the address. It returns
// jmap.ErrUnauthorized for a wrong or revoked app password, and one of the scope
// errors (ErrAddressMismatch, ...) when the key doesn't cover the address.
func Open(ctx context.Context, c *jmap.Client, address string) (*Store, error) {
	sess, err := c.Session(ctx)
	if err != nil {
		return nil, err
	}
	if err := CheckAccounts(sess); err != nil {
		return nil, err
	}
	acct, err := sess.MailAccountID()
	if err != nil {
		return nil, err
	}
	s := &Store{c: c, accountID: acct}
	all, _, err := s.mailboxes(ctx)
	if err != nil {
		return nil, err
	}
	scope, err := ResolveScope(all, address)
	if err != nil {
		return nil, err
	}
	s.address, s.rootID = scope.Address, scope.Root.ID
	return s, nil
}

func (s *Store) Address() string { return s.address }

// RootID is the address's top-level mailbox; its folders are below it.
func (s *Store) RootID() string { return s.rootID }

func (s *Store) call(ctx context.Context, name string, args map[string]any, out any) error {
	args["accountId"] = s.accountID
	inv, err := jmap.NewCall(name, "c", args)
	if err != nil {
		return err
	}
	resp, err := s.c.Call(ctx, using, inv)
	if err != nil {
		return err
	}
	return resp.Decode("c", out)
}

func (s *Store) mailboxes(ctx context.Context) ([]jmap.Mailbox, string, error) {
	var g jmap.GetResponse[jmap.Mailbox]
	if err := s.call(ctx, "Mailbox/get", map[string]any{}, &g); err != nil {
		return nil, "", err
	}
	return g.List, g.State, nil
}

// FoldersStillThere asks Mailflare about folders a listing no longer showed, one by
// one: it returns those that still exist below the address's root. A folder that is
// neither returned nor reported missing is ErrIncomplete.
func (s *Store) FoldersStillThere(ctx context.Context, ids []string) ([]string, error) {
	answered := map[string]bool{}
	var there []string
	for i := 0; i < len(ids); i += getBatch { // Mailflare's maxObjectsInGet
		var g jmap.GetResponse[jmap.Mailbox]
		if err := s.call(ctx, "Mailbox/get", map[string]any{"ids": ids[i:min(i+getBatch, len(ids))]}, &g); err != nil {
			return nil, err
		}
		for _, id := range g.NotFound {
			answered[id] = true
		}
		for _, m := range g.List {
			answered[m.ID] = true
			if m.ParentID != nil && *m.ParentID == s.rootID {
				there = append(there, m.ID)
			}
		}
	}
	for _, id := range ids {
		if !answered[id] {
			return nil, fmt.Errorf("%w: Mailbox/get left out %s", ErrIncomplete, id)
		}
	}
	return there, nil
}

// Folders returns the address's folders (every mailbox below its root; Mailflare
// has one level) and the Mailbox state.
func (s *Store) Folders(ctx context.Context) ([]jmap.Mailbox, string, error) {
	all, state, err := s.mailboxes(ctx)
	if err != nil {
		return nil, "", err
	}
	return Descendants(all, s.rootID), state, nil
}

// Descendants returns the mailboxes below root, parents before children.
func Descendants(all []jmap.Mailbox, root string) []jmap.Mailbox {
	var out []jmap.Mailbox
	parents := map[string]bool{root: true}
	for added := true; added; {
		added = false
		for _, m := range all {
			if m.ParentID != nil && parents[*m.ParentID] && !parents[m.ID] {
				parents[m.ID] = true
				out = append(out, m)
				added = true
			}
		}
	}
	return out
}

// ErrIncomplete means Mailflare's answer left something out that the bridge asked for
// (a short listing page, an email neither returned nor reported missing, an email in no
// mailbox). The caller must retry: treating the gap as "gone" would expunge messages.
var ErrIncomplete = errors.New("mailflare: incomplete answer")

// listAttempts bounds how often ListFolder starts over because the folder kept shifting.
const listAttempts = 5

// ListFolder returns the IDs of every email in a folder, newest first.
//
// It pages by position, and each page after the first re-reads the last id of the page
// before. Mail arriving at the top while the folder is listed pushes that id down: the
// repeats are dropped. Mail leaving from above pushes it up past the page start, which
// would skip ids at the boundary: the listing starts over. A page that ends before
// Mailflare's own total is ErrIncomplete, never the end of the folder.
func (s *Store) ListFolder(ctx context.Context, folderID string) ([]string, error) {
	for range listAttempts {
		ids, stable, err := s.listOnce(ctx, folderID)
		if err != nil || stable {
			return ids, err
		}
	}
	return nil, fmt.Errorf("%w: folder %s kept changing while it was listed", ErrIncomplete, folderID)
}

func (s *Store) listOnce(ctx context.Context, folderID string) (ids []string, stable bool, err error) {
	seen := map[string]bool{}
	next := 0 // position after the last id read
	for {
		start := next
		if len(ids) > 0 {
			start-- // overlap by one
		}
		var qr jmap.QueryResponse
		if err := s.call(ctx, "Email/query", map[string]any{
			"filter":         map[string]any{"inMailbox": folderID},
			"sort":           []map[string]any{{"property": "receivedAt", "isAscending": false}},
			"position":       start,
			"limit":          queryPage,
			"calculateTotal": true,
		}, &qr); err != nil {
			return nil, false, err
		}
		if qr.Total == nil {
			return nil, false, fmt.Errorf("%w: Email/query of %s gave no total", ErrIncomplete, folderID)
		}
		page := qr.IDs
		if len(ids) > 0 {
			k := slices.Index(page, ids[len(ids)-1])
			if k < 0 {
				return nil, false, nil // shifted up (or the last id left): ids may have been skipped
			}
			page = page[k+1:]
		}
		for _, id := range page {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		next = start + len(qr.IDs)
		if len(qr.IDs) < queryPage {
			if next < *qr.Total {
				return nil, false, fmt.Errorf("%w: Email/query of %s stopped at %d of %d", ErrIncomplete, folderID, next, *qr.Total)
			}
			return ids, true, nil
		}
	}
}

// GetEmails fetches emails in batches. IDs Mailflare reports as notFound (destroyed
// since) are left out. Every other id must come back, in a mailbox: otherwise the
// answer is ErrIncomplete. The returned state is the Email state of the last batch.
func (s *Store) GetEmails(ctx context.Context, ids []string) ([]jmap.Email, string, error) {
	var out []jmap.Email
	state := ""
	for i := 0; i < len(ids); i += getBatch {
		batch := ids[i:min(i+getBatch, len(ids))]
		var g jmap.GetResponse[jmap.Email]
		if err := s.call(ctx, "Email/get", map[string]any{
			"ids": batch, "properties": emailProps,
		}, &g); err != nil {
			return nil, "", err
		}
		answered := map[string]bool{}
		for _, id := range g.NotFound {
			answered[id] = true
		}
		for _, e := range g.List {
			if len(e.MailboxIDs) == 0 {
				return nil, "", fmt.Errorf("%w: Email/get gave %s without a mailbox", ErrIncomplete, e.ID)
			}
			answered[e.ID] = true
		}
		for _, id := range batch {
			if !answered[id] {
				return nil, "", fmt.Errorf("%w: Email/get left out %s", ErrIncomplete, id)
			}
		}
		out = append(out, g.List...)
		state = g.State
	}
	return out, state, nil
}

// EmailState returns the current Email state without fetching any email.
func (s *Store) EmailState(ctx context.Context) (string, error) {
	var g jmap.GetResponse[jmap.Email]
	if err := s.call(ctx, "Email/get", map[string]any{"ids": []string{}, "properties": []string{"id"}}, &g); err != nil {
		return "", err
	}
	return g.State, nil
}

// MaxDownload is the most bytes read for one message. It is not a limit on what users
// may receive: Mailflare refuses inbound mail with over 25 MB of attachments, which is
// about 34 MB of base64, so this sits well above that and only stops a server that
// streams without end (a message is held whole in memory when handed to gluon).
// A variable for tests.
var MaxDownload int64 = 64 << 20

// ErrMessageTooLarge means a message is bigger than MaxDownload; it was not read in full.
var ErrMessageTooLarge = errors.New("mailflare: message larger than the bridge will hold in memory")

// Download returns a message's raw RFC 5322 bytes, reading at most MaxDownload of them.
func (s *Store) Download(ctx context.Context, blobID string) ([]byte, error) {
	body, err := s.c.Download(ctx, s.accountID, blobID)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	raw, err := io.ReadAll(io.LimitReader(body, MaxDownload+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > MaxDownload {
		return nil, fmt.Errorf("%w (over %d bytes)", ErrMessageTooLarge, MaxDownload)
	}
	return raw, nil
}

// DownloadToFile streams a message into a new file in dir while it arrives, so nothing
// of it is held in memory, and stops at MaxDownload bytes (ErrMessageTooLarge; the
// partial file is removed). It returns the file's path and size; the caller removes it.
func (s *Store) DownloadToFile(ctx context.Context, blobID, dir string) (string, int64, error) {
	body, err := s.c.Download(ctx, s.accountID, blobID)
	if err != nil {
		return "", 0, err
	}
	defer body.Close()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", 0, err
	}
	f, err := os.CreateTemp(dir, "dl-*")
	if err != nil {
		return "", 0, err
	}
	n, err := io.Copy(f, io.LimitReader(body, MaxDownload+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > MaxDownload {
		err = fmt.Errorf("%w (over %d bytes)", ErrMessageTooLarge, MaxDownload)
	}
	if err != nil {
		os.Remove(f.Name())
		return "", 0, err
	}
	return f.Name(), n, nil
}

// Changes is one poll's result.
type Changes struct {
	Email          jmap.ChangesResponse
	MailboxState   string
	MailboxChanged bool // Mailflare reports every mailbox as updated, so re-read them all
}

// Changes asks for Email and Mailbox changes since the given states in one request.
// It returns ErrCannotCalculateChanges if either state is too old.
func (s *Store) Changes(ctx context.Context, emailState, mailboxState string) (Changes, error) {
	ec, _ := jmap.NewCall("Email/changes", "e", map[string]any{"accountId": s.accountID, "sinceState": emailState, "maxChanges": maxChanges})
	mc, _ := jmap.NewCall("Mailbox/changes", "m", map[string]any{"accountId": s.accountID, "sinceState": mailboxState, "maxChanges": maxChanges})
	resp, err := s.c.Call(ctx, using, ec, mc)
	if err != nil {
		return Changes{}, err
	}
	var out Changes
	if err := resp.Decode("e", &out.Email); err != nil {
		return Changes{}, changesErr(err)
	}
	var m jmap.ChangesResponse
	if err := resp.Decode("m", &m); err != nil {
		return Changes{}, changesErr(err)
	}
	if out.Email.NewState == "" || m.NewState == "" {
		return Changes{}, fmt.Errorf("%w: changes without a new state", ErrIncomplete)
	}
	out.MailboxState = m.NewState
	out.MailboxChanged = m.NewState != mailboxState
	return out, nil
}

func changesErr(err error) error {
	var me *jmap.MethodError
	if errors.As(err, &me) && me.Type == "cannotCalculateChanges" {
		return fmt.Errorf("%w: %s", ErrCannotCalculateChanges, me.Description)
	}
	return err
}

// SetKeyword sets or clears one keyword ($seen, $flagged) on emails. Mailflare stores
// only those two; other flags stay local.
func (s *Store) SetKeyword(ctx context.Context, ids []string, keyword string, on bool) error {
	for i := 0; i < len(ids); i += 100 {
		update := map[string]any{}
		for _, id := range ids[i:min(i+100, len(ids))] {
			var v any // JSON null removes the keyword
			if on {
				v = true
			}
			update[id] = map[string]any{"keywords/" + keyword: v}
		}
		var r struct {
			NotUpdated map[string]jmap.MethodError `json:"notUpdated"`
		}
		if err := s.call(ctx, "Email/set", map[string]any{"update": update}, &r); err != nil {
			return err
		}
		if len(r.NotUpdated) > 0 {
			var msgs []string
			for id, e := range r.NotUpdated {
				msgs = append(msgs, id+": "+e.Error())
			}
			return fmt.Errorf("mailflare: Email/set %s refused: %s", keyword, strings.Join(msgs, "; "))
		}
	}
	return nil
}

// refused joins the per-object errors of a /set response.
func refused(what string, m map[string]jmap.MethodError) error {
	if len(m) == 0 {
		return nil
	}
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var parts []string
	for _, id := range ids {
		e := m[id]
		parts = append(parts, id+": "+e.Error())
	}
	return fmt.Errorf("mailflare: %s refused: %w (%s)", what, firstErr(m, ids[0]), strings.Join(parts, "; "))
}

func firstErr(m map[string]jmap.MethodError, id string) error { e := m[id]; return &e }

// MoveEmails moves emails into one folder of this address (Mailflare: exactly one
// folder per email; not into Drafts or Sent). The email IDs stay the same.
func (s *Store) MoveEmails(ctx context.Context, ids []string, folderID string) error {
	for i := 0; i < len(ids); i += 100 {
		update := map[string]any{}
		for _, id := range ids[i:min(i+100, len(ids))] {
			update[id] = map[string]any{"mailboxIds": map[string]bool{folderID: true}}
		}
		var r struct {
			NotUpdated map[string]jmap.MethodError `json:"notUpdated"`
		}
		if err := s.call(ctx, "Email/set", map[string]any{"update": update}, &r); err != nil {
			return err
		}
		if err := refused("move", r.NotUpdated); err != nil {
			return err
		}
	}
	return nil
}

// DestroyEmails deletes emails the way Mailflare does: into Trash, or permanently
// when they are already in Trash or Drafts.
func (s *Store) DestroyEmails(ctx context.Context, ids []string) error {
	for i := 0; i < len(ids); i += 100 {
		var r struct {
			NotDestroyed map[string]jmap.MethodError `json:"notDestroyed"`
		}
		if err := s.call(ctx, "Email/set", map[string]any{"destroy": ids[i:min(i+100, len(ids))]}, &r); err != nil {
			return err
		}
		if err := refused("destroy", r.NotDestroyed); err != nil {
			return err
		}
	}
	return nil
}

// CreateFolder makes a user folder directly under the address and returns its ID.
func (s *Store) CreateFolder(ctx context.Context, name string) (string, error) {
	var r struct {
		Created    map[string]struct{ ID string } `json:"created"`
		NotCreated map[string]jmap.MethodError    `json:"notCreated"`
	}
	if err := s.call(ctx, "Mailbox/set", map[string]any{"create": map[string]any{"n": map[string]any{"name": name, "parentId": s.rootID}}}, &r); err != nil {
		return "", err
	}
	if err := refused("create folder", r.NotCreated); err != nil {
		return "", err
	}
	return r.Created["n"].ID, nil
}

func (s *Store) RenameFolder(ctx context.Context, id, name string) error {
	var r struct {
		NotUpdated map[string]jmap.MethodError `json:"notUpdated"`
	}
	if err := s.call(ctx, "Mailbox/set", map[string]any{"update": map[string]any{id: map[string]any{"name": name}}}, &r); err != nil {
		return err
	}
	return refused("rename folder", r.NotUpdated)
}

// DeleteFolder removes an empty user folder (Mailflare refuses a non-empty one).
func (s *Store) DeleteFolder(ctx context.Context, id string) error {
	var r struct {
		NotDestroyed map[string]jmap.MethodError `json:"notDestroyed"`
	}
	if err := s.call(ctx, "Mailbox/set", map[string]any{"destroy": []string{id}}, &r); err != nil {
		return err
	}
	return refused("delete folder", r.NotDestroyed)
}

// ImportDraft stores raw RFC 5322 bytes as a draft in the Drafts folder and returns
// the new email's ID. Mailflare keeps the bytes verbatim.
func (s *Store) ImportDraft(ctx context.Context, draftsFolderID string, raw []byte, seen bool) (string, error) {
	up, err := s.c.Upload(ctx, s.accountID, "message/rfc822", raw)
	if err != nil {
		return "", err
	}
	kw := map[string]bool{"$draft": true}
	if seen {
		kw["$seen"] = true
	}
	var r struct {
		Created    map[string]struct{ ID string } `json:"created"`
		NotCreated map[string]jmap.MethodError    `json:"notCreated"`
	}
	if err := s.call(ctx, "Email/import", map[string]any{"emails": map[string]any{
		"d": map[string]any{"blobId": up.BlobID, "mailboxIds": map[string]bool{draftsFolderID: true}, "keywords": kw},
	}}, &r); err != nil {
		return "", err
	}
	if err := refused("import draft", r.NotCreated); err != nil {
		return "", err
	}
	return r.Created["d"].ID, nil
}

// SubmitError describes why Mailflare would not send a message, in the terms SMTP
// needs to answer the client.
type SubmitError struct {
	Kind SubmitKind
	Msg  string
}

type SubmitKind int

const (
	SubmitTransient SubmitKind = iota // try again later (451)
	SubmitRefused                     // Mailflare won't send it (550)
	SubmitBadSender                   // the identity isn't allowed (553)
	SubmitTooLarge                    // (552)
)

func (e *SubmitError) Error() string { return "mailflare: send refused: " + e.Msg }

// SubmitUnknownError means the submission request failed in a way that leaves it
// unknown whether Mailflare sent the message (the request may have arrived), and
// asking Mailflare afterwards failed too. EmailSubmission/set has no idempotency key,
// so the bridge must not simply submit again: DraftID tells, once Mailflare answers,
// whether it went out (see DraftSent).
type SubmitUnknownError struct {
	DraftID string
	Err     error
}

func (e *SubmitUnknownError) Error() string {
	return "mailflare: unknown whether the message was sent (draft " + e.DraftID + "): " + e.Err.Error()
}

func (e *SubmitUnknownError) Unwrap() error { return e.Err }

// resolveTimeout bounds the check after a failed submission; it runs even when the
// caller's context has run out (the send itself may have used it all up).
const resolveTimeout = 30 * time.Second

// DraftSent tells whether a submitted draft was sent: Mailflare removes a draft it
// sends (and files its own copy in Sent), so a draft that is gone or no longer in
// Drafts was sent, and one still in Drafts was not.
func (s *Store) DraftSent(ctx context.Context, draftID, draftsFolderID string) (bool, error) {
	emails, _, err := s.GetEmails(ctx, []string{draftID})
	if err != nil {
		return false, err
	}
	return len(emails) == 0 || !emails[0].MailboxIDs[draftsFolderID], nil
}

// Submit sends raw as this address: it imports the message as a draft and submits
// it (Mailflare then rebuilds and sends it, filing its own copy in Sent), and returns
// the ID of the Sent email. Errors are *SubmitError when Mailflare refused,
// *SubmitUnknownError when it may have sent it, otherwise errors that mean it was not
// sent (and no draft is left behind).
//
// The EmailSubmission/set request is never repeated. If it fails, the draft tells
// whether it went out: sent means success (with an empty Sent email ID: the answer that
// carried it was lost); not sent means the draft is removed and the error returned.
func (s *Store) Submit(ctx context.Context, draftsFolderID string, raw []byte) (string, error) {
	identity, err := s.identity(ctx)
	if err != nil {
		return "", err
	}
	draft, err := s.ImportDraft(ctx, draftsFolderID, raw, true)
	if err != nil {
		var me *jmap.MethodError
		if errors.As(err, &me) {
			kind := SubmitRefused
			if me.Type == "tooLarge" {
				kind = SubmitTooLarge
			}
			return "", &SubmitError{kind, me.Error()}
		}
		if errors.Is(err, jmap.ErrTooLarge) {
			return "", &SubmitError{SubmitTooLarge, err.Error()}
		}
		return "", err
	}
	var r struct {
		Created map[string]struct {
			EmailID string `json:"emailId"`
		} `json:"created"`
		NotCreated map[string]jmap.MethodError `json:"notCreated"`
	}
	sub, _ := jmap.NewCall("EmailSubmission/set", "s", map[string]any{"accountId": s.accountID, "create": map[string]any{
		"s": map[string]any{"identityId": identity, "emailId": draft},
	}})
	resp, err := s.c.Call(ctx, append(slices.Clone(using), jmap.CapSubmission), sub)
	if err == nil {
		err = resp.Decode("s", &r)
		var me *jmap.MethodError
		if errors.As(err, &me) { // the whole call was refused: nothing was sent
			s.removeDraft(ctx, draft)
			return "", &SubmitError{SubmitRefused, me.Error()}
		}
	}
	if err != nil {
		return s.afterFailedSubmit(ctx, draftsFolderID, draft, err)
	}
	if e, ok := r.NotCreated["s"]; ok {
		s.removeDraft(ctx, draft) // not sent: don't leave the draft behind
		kind := SubmitRefused
		switch {
		case e.Type == "invalidProperties" && slices.Contains(e.Properties, "identityId"):
			kind = SubmitBadSender
		case e.Type == "tooLarge":
			kind = SubmitTooLarge
		}
		return "", &SubmitError{kind, e.Error()}
	}
	return r.Created["s"].EmailID, nil
}

// afterFailedSubmit finds out, by looking at the draft, whether a submission whose
// request failed went out.
func (s *Store) afterFailedSubmit(ctx context.Context, draftsFolderID, draft string, err error) (string, error) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resolveTimeout)
	defer cancel()
	sent, rerr := s.DraftSent(rctx, draft, draftsFolderID)
	switch {
	case rerr != nil:
		// Keep both errors in the chain: if the check was refused with a 401 the password
		// is gone, and the caller has to see that as well as the unknown outcome.
		return "", &SubmitUnknownError{DraftID: draft, Err: errors.Join(err, rerr)}
	case sent:
		return "", nil
	}
	s.removeDraft(rctx, draft)
	return "", err
}

// removeDraft deletes a draft that was not sent (best effort: a leftover draft is
// visible to the user and harmless).
func (s *Store) removeDraft(ctx context.Context, id string) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resolveTimeout)
	defer cancel()
	_ = s.DestroyEmails(rctx, []string{id})
}

// RemoveDraft deletes a draft that DraftSent said was not sent.
func (s *Store) RemoveDraft(ctx context.Context, id string) { s.removeDraft(ctx, id) }

// identity returns the sending identity for this address.
func (s *Store) identity(ctx context.Context) (string, error) {
	var ids jmap.GetResponse[struct {
		ID    string `json:"id"`
		Email string `json:"email"`
	}]
	idCall, _ := jmap.NewCall("Identity/get", "i", map[string]any{"accountId": s.accountID})
	resp, err := s.c.Call(ctx, append(slices.Clone(using), jmap.CapSubmission), idCall)
	if err != nil {
		return "", err
	}
	if err := resp.Decode("i", &ids); err != nil {
		return "", err
	}
	for _, i := range ids.List {
		if strings.EqualFold(i.Email, s.address) {
			return i.ID, nil
		}
	}
	return "", &SubmitError{SubmitBadSender, "no sending identity for " + s.address}
}
