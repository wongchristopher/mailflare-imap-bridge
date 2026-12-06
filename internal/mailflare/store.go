package mailflare

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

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

// ListFolder returns the IDs of every email in a folder, newest first.
func (s *Store) ListFolder(ctx context.Context, folderID string) ([]string, error) {
	var ids []string
	for pos := 0; ; pos += queryPage {
		var qr jmap.QueryResponse
		if err := s.call(ctx, "Email/query", map[string]any{
			"filter":         map[string]any{"inMailbox": folderID},
			"sort":           []map[string]any{{"property": "receivedAt", "isAscending": false}},
			"position":       pos,
			"limit":          queryPage,
			"calculateTotal": true,
		}, &qr); err != nil {
			return nil, err
		}
		ids = append(ids, qr.IDs...)
		if len(qr.IDs) < queryPage || (qr.Total != nil && len(ids) >= *qr.Total) {
			return ids, nil
		}
	}
}

// GetEmails fetches emails in batches. IDs Mailflare doesn't know (destroyed since)
// are left out. The returned state is the Email state of the last batch.
func (s *Store) GetEmails(ctx context.Context, ids []string) ([]jmap.Email, string, error) {
	var out []jmap.Email
	state := ""
	for i := 0; i < len(ids); i += getBatch {
		var g jmap.GetResponse[jmap.Email]
		if err := s.call(ctx, "Email/get", map[string]any{
			"ids": ids[i:min(i+getBatch, len(ids))], "properties": emailProps,
		}, &g); err != nil {
			return nil, "", err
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

// Download returns a message's raw RFC 5322 bytes.
func (s *Store) Download(ctx context.Context, blobID string) ([]byte, error) {
	body, err := s.c.Download(ctx, s.accountID, blobID)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return io.ReadAll(body)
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

// Submit sends raw as this address: it imports the message as a draft and submits
// it (Mailflare then rebuilds and sends it, filing its own copy in Sent), and
// returns the ID of the Sent email. If the submission fails, the draft is removed
// again. Errors are *SubmitError when Mailflare answered, otherwise transport errors.
func (s *Store) Submit(ctx context.Context, draftsFolderID string, raw []byte) (string, error) {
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
	identity := ""
	for _, i := range ids.List {
		if strings.EqualFold(i.Email, s.address) {
			identity = i.ID
		}
	}
	if identity == "" {
		return "", &SubmitError{SubmitBadSender, "no sending identity for " + s.address}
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
	resp, err = s.c.Call(ctx, append(slices.Clone(using), jmap.CapSubmission), sub)
	if err == nil {
		err = resp.Decode("s", &r)
	}
	if err != nil {
		// Unknown whether it was sent; leave the draft (deleting it could hide a sent mail).
		return "", err
	}
	if e, ok := r.NotCreated["s"]; ok {
		_ = s.DestroyEmails(ctx, []string{draft}) // not sent: don't leave the draft behind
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
