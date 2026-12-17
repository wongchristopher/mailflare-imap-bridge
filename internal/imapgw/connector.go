package imapgw

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/ProtonMail/gluon/connector"
	"github.com/ProtonMail/gluon/imap"

	"mailflare-imap-bridge/internal/jmap"
	"mailflare-imap-bridge/internal/mailflare"
)

// Login failure limits per address. gluon's own lockout is
// server-wide, so the bridge disables it and limits here instead.
const (
	maxFailures   = 5
	failureWindow = 15 * time.Minute
	verifyTimeout = 10 * time.Second
)

// ErrNotLoggedIn means no mail app has logged in to this address since the bridge
// started, so the bridge has no app password to reach Mailflare with.
var ErrNotLoggedIn = errors.New("imapgw: no verified login for this address yet")

// Options configure a Connector.
type Options struct {
	MailflareURL  string
	HTTP          *http.Client // nil: jmap's default
	PollInterval  time.Duration
	StatePath     string // where the sync engine keeps its JMAP states
	Log           *slog.Logger
	FirstSyncWait time.Duration // how long the first login waits for the first sync; 0: 20 s
}

func (o Options) firstSyncWait() time.Duration {
	if o.FirstSyncWait > 0 {
		return o.FirstSyncWait
	}
	return 20 * time.Second
}

// Connector is gluon's view of one Mailflare address. The app password is learned
// from the first successful login and kept in memory only.
type Connector struct {
	addr    string
	opts    Options
	log     *slog.Logger
	updates chan imap.Update

	mu       sync.Mutex
	store    *mailflare.Store
	pwHash   [sha256.Size]byte
	failures []time.Time
	closed   bool          // the account was removed: no more logins or sends
	verify   chan struct{} // one password check with Mailflare at a time
	loggedIn chan struct{} // closed-and-replaced signal for the sync engine
	dropped  chan struct{} // closed-and-replaced when the password is dropped
	synced   chan struct{} // closed-and-replaced after each successful sync
	pollNow  chan struct{}
	eng      engine
	sent     sentTracker
	doubts   doubtTracker
	// submitting counts sends in flight: Mailflare files its copy in Sent before the
	// bridge learns its id, so the sync holds new Sent emails back meanwhile.
	submitting atomic.Int32
	now        func() time.Time
	open       func(ctx context.Context, password string) (*mailflare.Store, error)
	// onRevoked runs when Mailflare rejects the app password in use (the server ends
	// the account's IMAP sessions). Set before the connector is used.
	onRevoked func()
}

// New makes the connector for addr (already normalized).
func New(addr string, opts Options) *Connector {
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	c := &Connector{
		addr:     addr,
		opts:     opts,
		log:      opts.Log.With("account", addr),
		updates:  make(chan imap.Update, 256),
		loggedIn: make(chan struct{}),
		dropped:  make(chan struct{}),
		synced:   make(chan struct{}),
		pollNow:  make(chan struct{}, 1),
		verify:   make(chan struct{}, 1),
		now:      time.Now,
	}
	c.eng.touched, c.eng.recheck = map[string]uint64{}, map[string]bool{}
	c.open = func(ctx context.Context, password string) (*mailflare.Store, error) {
		jc := jmap.New(opts.MailflareURL, addr, password)
		if opts.HTTP != nil {
			jc.HTTP = opts.HTTP
		}
		return mailflare.Open(ctx, jc, addr)
	}
	return c
}

func (c *Connector) Address() string { return c.addr }

// Store returns the Mailflare store of the last verified login, or ErrNotLoggedIn.
func (c *Connector) Store() (*mailflare.Store, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.store == nil {
		return nil, ErrNotLoggedIn
	}
	return c.store, nil
}

// LoggedIn returns a channel that is closed at the next successful verification.
func (c *Connector) LoggedIn() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loggedIn
}

// close is called when the account is removed: sessions that already logged in (SMTP
// keeps the connector) can't use it any more, and no new login succeeds.
func (c *Connector) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.dropLocked()
}

// dropLocked forgets the password and wakes logins waiting for the first sync.
func (c *Connector) dropLocked() {
	c.store = nil
	c.pwHash = [sha256.Size]byte{}
	close(c.dropped)
	c.dropped = make(chan struct{})
}

// Forget drops the app password after Mailflare rejected it (revoked, or the account
// password changed). The next login has to verify again.
func (c *Connector) Forget() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dropLocked()
}

// normalizePassword removes whitespace: Mailflare shows app passwords in groups of
// four, and a spaced copy is rejected with 401.
func normalizePassword(p []byte) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, string(p))
}

// Authorize is called by gluon for every connector on every login, under gluon's
// login lock, so the common cases return without network calls: another address,
// a password already verified, or an address over its failure limit.
func (c *Connector) Authorize(ctx context.Context, username string, password []byte) bool {
	if !strings.EqualFold(strings.TrimSpace(username), c.addr) {
		return false
	}
	pw := normalizePassword(password)
	hash := sha256.Sum256([]byte(pw))

	// cached reports a password already verified; limited reports an address over its
	// failure limit. Both are checked again once it's this login's turn to verify:
	// checks run one at a time, so concurrent guesses can't all slip under the limit.
	cached := func() (ok, limited bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.closed {
			return false, true
		}
		if c.store != nil && subtle.ConstantTimeCompare(hash[:], c.pwHash[:]) == 1 {
			return true, false
		}
		now := c.now()
		recent := c.failures[:0]
		for _, t := range c.failures {
			if now.Sub(t) < failureWindow {
				recent = append(recent, t)
			}
		}
		c.failures = recent
		return false, len(recent) >= maxFailures
	}
	if ok, limited := cached(); ok || limited {
		if limited {
			c.log.Warn("login refused: too many failures", "window", failureWindow)
		}
		return ok
	}
	select {
	case c.verify <- struct{}{}:
		defer func() { <-c.verify }()
	case <-ctx.Done():
		return false
	}
	if ok, limited := cached(); ok || limited {
		if limited {
			c.log.Warn("login refused: too many failures", "window", failureWindow)
		}
		return ok
	}

	vctx, cancel := context.WithTimeout(ctx, verifyTimeout)
	defer cancel()
	store, err := c.open(vctx, pw)

	c.mu.Lock()
	if err == nil && c.closed { // removed while we were checking
		c.mu.Unlock()
		return false
	}
	if err != nil {
		defer c.mu.Unlock()
		// Mailflare being unreachable is not the user's fault: don't count it.
		if errors.Is(err, jmap.ErrUnauthorized) || isScopeErr(err) {
			c.failures = append(c.failures, c.now())
			c.log.Info("login rejected", "err", err)
		} else {
			c.log.Error("login: could not reach Mailflare", "err", err)
		}
		return false
	}
	c.store, c.pwHash, c.failures = store, hash, nil
	// The first login of an account has nothing to show until the first sync is done.
	// A client that lists folders right away (isync does, once) would see none and
	// give up, so hold the login until the sync finishes, for a bounded time.
	c.eng.mu.Lock()
	fresh := c.eng.st.EmailState == "" || c.eng.st.MailboxState == ""
	c.eng.mu.Unlock()
	synced, dropped := c.synced, c.dropped
	close(c.loggedIn)
	c.loggedIn = make(chan struct{})
	c.mu.Unlock()
	c.log.Info("login verified with Mailflare")
	if fresh {
		select {
		case <-synced:
		case <-time.After(c.opts.firstSyncWait()):
			c.log.Warn("first sync still running; letting the login through")
		case <-dropped:
		case <-ctx.Done():
		}
		// Mailflare may have rejected the password during that sync (revoked): the
		// bridge ended the account's sessions then, before this one existed.
		select {
		case <-dropped:
			c.log.Info("login refused: the password was dropped during the first sync")
			return false
		default:
		}
	}
	return true
}

func isScopeErr(err error) bool {
	return errors.Is(err, mailflare.ErrAddressMismatch) || errors.Is(err, mailflare.ErrNoAddress) ||
		errors.Is(err, mailflare.ErrMultipleAccounts)
}

// --- gluon connector.Connector ---

func (c *Connector) Init(context.Context, connector.IMAPState) error { return nil }

func (c *Connector) GetUpdates() <-chan imap.Update { return c.updates }

func (c *Connector) Close(context.Context) error { return nil }

func (c *Connector) GetMailboxVisibility(context.Context, imap.MailboxID) imap.MailboxVisibility {
	return imap.Visible
}

// GetMessageLiteral is gluon's cache miss: download the raw message again.
func (c *Connector) GetMessageLiteral(ctx context.Context, id imap.MessageID) ([]byte, error) {
	s, err := c.Store()
	if err != nil {
		return nil, err
	}
	emails, _, err := s.GetEmails(ctx, []string{string(id)})
	if err != nil {
		return nil, c.checkAuth(err)
	}
	if len(emails) == 0 {
		return nil, fmt.Errorf("imapgw: message %s no longer exists", id)
	}
	raw, err := s.Download(ctx, emails[0].BlobID)
	return raw, c.checkAuth(err)
}

// checkAuth forgets the password when Mailflare says it is no longer valid.
func (c *Connector) checkAuth(err error) error {
	if errors.Is(err, jmap.ErrUnauthorized) {
		c.log.Warn("Mailflare rejected the app password; ending its sessions and waiting for a new login")
		c.Forget()
		if c.onRevoked != nil {
			c.onRevoked()
		}
	}
	return err
}

func (c *Connector) MarkMessagesSeen(ctx context.Context, _ connector.IMAPStateWrite, ids []imap.MessageID, seen bool) (err error) {
	defer c.traceOp("seen", &err, "count", len(ids), "on", seen)
	return c.setKeyword(ctx, ids, "$seen", kSeen, seen)
}

func (c *Connector) MarkMessagesFlagged(ctx context.Context, _ connector.IMAPStateWrite, ids []imap.MessageID, flagged bool) (err error) {
	defer c.traceOp("flagged", &err, "count", len(ids), "on", flagged)
	return c.setKeyword(ctx, ids, "$flagged", kFlagged, flagged)
}

// MarkMessagesForwarded: Mailflare has no $forwarded; gluon keeps it locally.
func (c *Connector) MarkMessagesForwarded(context.Context, connector.IMAPStateWrite, []imap.MessageID, bool) error {
	return nil
}

func (c *Connector) setKeyword(ctx context.Context, ids []imap.MessageID, keyword string, bit uint8, on bool) error {
	s, err := c.Store()
	if err != nil {
		return err
	}
	strs := make([]string, len(ids))
	for i, id := range ids {
		strs[i] = string(id)
	}
	if err := s.SetKeyword(ctx, strs, keyword, on); err != nil {
		return c.checkAuth(err)
	}
	c.noteFlags(ids, bit, on)
	return nil
}

// CreateMailbox makes a user folder directly under the address (Mailflare has no
// nesting). The names INBOX, Sent, Drafts, Archive, Junk and Trash belong to the
// system folders.
func (c *Connector) CreateMailbox(ctx context.Context, _ connector.IMAPStateWrite, name []string) (mb imap.Mailbox, err error) {
	defer c.traceOp("create folder", &err, "name", strings.Join(name, "/"))
	s, err := c.Store()
	if err != nil {
		return imap.Mailbox{}, err
	}
	if len(name) != 1 || IsReserved(name[0]) || strings.Contains(name[0], Delimiter) || c.nameTaken(name[0], "") {
		return imap.Mailbox{}, connector.ErrOperationNotAllowed
	}
	id, err := s.CreateFolder(ctx, name[0])
	if err != nil {
		return imap.Mailbox{}, c.writeErr("create folder", err)
	}
	f := Folder{ID: id, Name: []string{strings.TrimSpace(name[0])}}
	c.eng.mu.Lock()
	c.eng.st.Folders[id] = f
	c.eng.mu.Unlock()
	return gluonMailbox(f), nil
}

// nameTaken reports whether another folder (not except) has this name apart from case.
// Mailflare would accept it (its names are unique only with case), but MapFolders shows
// such a pair with a "u." prefix on one, so the client's folder would be renamed under
// it at the next folder sync.
func (c *Connector) nameTaken(name, except string) bool {
	name = strings.TrimSpace(name)
	for id, f := range c.foldersSnapshot() {
		if id != except && len(f.Name) == 1 && strings.EqualFold(f.Name[0], name) {
			return true
		}
	}
	return false
}

// UpdateMailboxName renames a user folder. System folders are fixed.
func (c *Connector) UpdateMailboxName(ctx context.Context, _ connector.IMAPStateWrite, id imap.MailboxID, newName []string) (err error) {
	defer c.traceOp("rename folder", &err, "from", c.folderLabel(string(id)), "to", strings.Join(newName, "/"))
	s, err := c.Store()
	if err != nil {
		return err
	}
	f, ok := c.folder(string(id))
	if !ok || f.Role != "" || len(newName) != 1 || IsReserved(newName[0]) || strings.Contains(newName[0], Delimiter) || c.nameTaken(newName[0], f.ID) {
		return connector.ErrOperationNotAllowed
	}
	if err := s.RenameFolder(ctx, string(id), newName[0]); err != nil {
		return c.writeErr("rename folder", err)
	}
	c.eng.mu.Lock()
	f.Name = []string{strings.TrimSpace(newName[0])}
	c.eng.st.Folders[string(id)] = f
	c.eng.mu.Unlock()
	return nil
}

// DeleteMailbox removes an empty user folder; Mailflare refuses a non-empty one.
func (c *Connector) DeleteMailbox(ctx context.Context, _ connector.IMAPStateWrite, id imap.MailboxID) (err error) {
	defer c.traceOp("delete folder", &err, "folder", c.folderLabel(string(id)))
	s, err := c.Store()
	if err != nil {
		return err
	}
	f, ok := c.folder(string(id))
	if !ok || f.Role != "" {
		return connector.ErrOperationNotAllowed
	}
	if err := s.DeleteFolder(ctx, string(id)); err != nil {
		return c.writeErr("delete folder", err)
	}
	c.eng.mu.Lock()
	delete(c.eng.st.Folders, string(id))
	c.eng.mu.Unlock()
	return nil
}

// fileSentCopy handles the client's APPEND to Sent after it sent through the bridge:
// it must match a submission by Message-ID, and then becomes that Sent message, with
// the client's own bytes. Anything else is refused: Mailflare can't import into Sent.
func (c *Connector) fileSentCopy(f Folder, literal []byte, date time.Time) (imap.Message, []byte, error) {
	p, ok := c.sent.take(messageIDOf(literal))
	if !ok {
		return imap.Message{}, nil, connector.ErrOperationNotAllowed
	}
	k := known{F: f.ID, K: kSeen}
	c.eng.mu.Lock()
	c.eng.st.Messages[p.emailID] = k
	c.touchLocked(p.emailID)
	c.eng.mu.Unlock()
	if date.IsZero() {
		date = p.at
	}
	return imap.Message{ID: imap.MessageID(p.emailID), Flags: flagSet(k, c.foldersSnapshot()), Date: date}, literal, nil
}

// maxUpload is Mailflare's maxSizeUpload.
const maxUpload = 10 << 20

// CreateMessage is APPEND. Into Drafts it imports the message as a draft, byte for
// byte; mail apps "edit" a draft by appending the new version and deleting the old
// one. Everywhere else it is refused: Mailflare imports only into Drafts. The one
// exception is Sent, which accepts the mail app's copy of a message the bridge itself
// submitted (see sent.go).
func (c *Connector) CreateMessage(ctx context.Context, _ connector.IMAPStateWrite, mbox imap.MailboxID, literal []byte, flags imap.FlagSet, date time.Time) (m imap.Message, lit []byte, err error) {
	defer c.traceOp("append", &err, "to", c.folderLabel(string(mbox)), "bytes", len(literal))
	s, err := c.Store()
	if err != nil {
		return imap.Message{}, nil, err
	}
	f, ok := c.folder(string(mbox))
	if ok && f.Role == "sent" {
		return c.fileSentCopy(f, literal, date)
	}
	if !ok || f.Role != "drafts" {
		return imap.Message{}, nil, connector.ErrOperationNotAllowed
	}
	if len(literal) > maxUpload {
		return imap.Message{}, nil, connector.ErrMessageSizeExceedsLimits
	}
	seen := flags.ContainsUnchecked(imap.FlagSeenLowerCase)
	id, err := s.ImportDraft(ctx, f.ID, literal, seen)
	if err != nil {
		return imap.Message{}, nil, c.writeErr("save draft", err)
	}
	k := known{F: f.ID}
	if seen {
		k.K |= kSeen
	}
	c.eng.mu.Lock()
	c.eng.st.Messages[id] = k
	c.touchLocked(id)
	c.eng.mu.Unlock()
	if date.IsZero() {
		date = c.now()
	}
	return imap.Message{ID: imap.MessageID(id), Flags: flagSet(k, c.foldersSnapshot()), Date: date}, literal, nil
}

// AddMessagesToMailbox is COPY: a Mailflare message lives in exactly one folder, so a
// copy can't be real. So it is done as a move: mail apps that don't
// use MOVE file a message with COPY to the target, then \Deleted and EXPUNGE on the
// original (delete, junk, archive, any folder). The message is moved at once; the
// EXPUNGE that follows finds it there already (RemoveMessagesFromMailbox). Into Sent
// and Drafts it is refused: Mailflare can't file mail there.
func (c *Connector) AddMessagesToMailbox(ctx context.Context, _ connector.IMAPStateWrite, ids []imap.MessageID, to imap.MailboxID) (err error) {
	defer c.traceOp("copy", &err, "count", len(ids), "to", c.folderLabel(string(to)))
	dest, ok := c.folder(string(to))
	if !ok || dest.Role == "sent" || dest.Role == "drafts" {
		return connector.ErrOperationNotAllowed
	}
	s, err := c.Store()
	if err != nil {
		return err
	}
	if err := s.MoveEmails(ctx, idStrings(ids), dest.ID); err != nil {
		return c.writeErr("copy", err)
	}
	c.noteMoved(ids, dest.ID)
	return nil
}

// MoveMessages moves emails to another folder. Mailflare keeps the email ID, so the
// message keeps its identity; returning true tells gluon the move is done remotely.
func (c *Connector) MoveMessages(ctx context.Context, _ connector.IMAPStateWrite, ids []imap.MessageID, from, to imap.MailboxID) (done bool, err error) {
	defer c.traceOp("move", &err, "count", len(ids), "from", c.folderLabel(string(from)), "to", c.folderLabel(string(to)))
	s, err := c.Store()
	if err != nil {
		return false, err
	}
	dest, ok := c.folder(string(to))
	if !ok || from == to {
		return false, connector.ErrOperationNotAllowed
	}
	if dest.Role == "drafts" || dest.Role == "sent" { // Mailflare: mail can't be moved into Drafts or Sent
		return false, connector.ErrOperationNotAllowed
	}
	if err := s.MoveEmails(ctx, idStrings(ids), string(to)); err != nil {
		return false, c.writeErr("move", err)
	}
	c.noteMoved(ids, string(to))
	return true, nil
}

// RemoveMessagesFromMailbox is EXPUNGE (or the delete half of a client's own
// move): Mailflare deletes permanently from Trash and Drafts, and everywhere else
// moves to Trash first, as its own delete does.
func (c *Connector) RemoveMessagesFromMailbox(ctx context.Context, _ connector.IMAPStateWrite, ids []imap.MessageID, mbox imap.MailboxID) (err error) {
	defer c.traceOp("expunge", &err, "count", len(ids), "from", c.folderLabel(string(mbox)))
	s, err := c.Store()
	if err != nil {
		return err
	}
	from, ok := c.folder(string(mbox))
	if !ok {
		return connector.ErrOperationNotAllowed
	}
	// Messages already filed in another folder (a COPY to Trash moved them there
	// first) are done: gluon only has to drop its copy in this folder.
	ids = c.stillIn(ids, from.ID)
	if len(ids) == 0 {
		return nil
	}
	if from.Role == "trash" || from.Role == "drafts" {
		if err := s.DestroyEmails(ctx, idStrings(ids)); err != nil {
			return c.writeErr("delete", err)
		}
	} else {
		trash, ok := c.folderByRole("trash")
		if !ok {
			return connector.ErrOperationNotAllowed
		}
		if err := s.MoveEmails(ctx, idStrings(ids), trash.ID); err != nil {
			return c.writeErr("delete", err)
		}
	}
	// gluon now drops the messages locally. Forget them, so that if they live on in
	// Trash the next poll creates them there.
	c.forgetMessages(ids)
	return nil
}

// stillIn returns the messages we don't know to have left folder: those that
// are recorded in it, and those we have no record of.
func (c *Connector) stillIn(ids []imap.MessageID, folder string) []imap.MessageID {
	c.eng.mu.Lock()
	defer c.eng.mu.Unlock()
	var out []imap.MessageID
	for _, id := range ids {
		if k, ok := c.eng.st.Messages[string(id)]; !ok || k.F == folder {
			out = append(out, id)
		}
	}
	return out
}

func idStrings(ids []imap.MessageID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = string(id)
	}
	return out
}

// writeErr turns a failed Mailflare write into what gluon tells the mail app: a
// refusal by Mailflare becomes a plain NO, anything else (network, 5xx) a temporary
// failure the app can retry.
func (c *Connector) writeErr(what string, err error) error {
	err = c.checkAuth(err)
	c.PollNow() // Mailflare may have done part of it: show what it did soon
	var me *jmap.MethodError
	if errors.As(err, &me) {
		c.log.Info("Mailflare refused "+what, "err", err)
		return connector.ErrOperationNotAllowed
	}
	c.log.Error(what+" failed", "err", err)
	return err
}

// traceOp logs a write a mail app asked for, with how it ended, so that "delete
// doesn't work" can be answered from the log: which command reached the bridge,
// which folders, how many messages, and whether it was done, refused or failed.
// Use it as: defer c.traceOp("move", &err, "from", a, "to", b)
func (c *Connector) traceOp(op string, errp *error, attrs ...any) {
	attrs = append(attrs, "op", op)
	if *errp != nil {
		c.log.Info("imap write failed", append(attrs, "err", *errp)...)
		return
	}
	c.log.Info("imap write", attrs...)
}

// folderLabel names a folder for the log: its role or name, never the raw ID alone.
func (c *Connector) folderLabel(id string) string {
	f, ok := c.folder(id)
	if !ok {
		return "unknown:" + id
	}
	if f.Role != "" {
		return f.Role
	}
	return strings.Join(f.Name, "/")
}

var _ connector.Connector = (*Connector)(nil)

// ErrNotReady means the first sync hasn't announced the folders yet.
var ErrNotReady = errors.New("imapgw: folders not synced yet")

// Submit sends a prepared message as this address (SMTP DATA) and returns the ID of
// the Sent email Mailflare filed ("" if Mailflare sent it but its answer was lost).
//
// retryKey identifies the client's exact message and envelope. When a submission's
// outcome is unknown (Mailflare may have sent it), the key is remembered; the mail
// app's retry of the same message then first asks Mailflare whether the earlier
// attempt went out, and is only submitted again if it did not.
func (c *Connector) Submit(ctx context.Context, raw []byte, messageID, retryKey string) (string, error) {
	s, err := c.Store()
	if err != nil {
		// The SMTP session logged in, so its password was dropped since (Mailflare
		// rejected it, or the account was removed): it has to log in again.
		return "", fmt.Errorf("%w: %w", jmap.ErrUnauthorized, err)
	}
	drafts, ok := c.folderByRole("drafts")
	if !ok {
		return "", ErrNotReady
	}
	c.submitting.Add(1)
	defer func() {
		if c.submitting.Add(-1) == 0 {
			c.eng.mu.Lock()
			held := c.eng.deferSent
			c.eng.deferSent = false
			c.eng.mu.Unlock()
			if held {
				c.PollNow()
			}
		}
	}()
	// An earlier attempt of this message may have gone out. One retry at a time resolves
	// that; a concurrent retry waits for it and shares its answer.
	var fl *flight
	wentOut := false
	defer func() {
		if fl != nil {
			c.doubts.finish(retryKey, fl, wentOut)
		}
	}()
	for fl == nil {
		d, ok := c.doubts.get(retryKey, c.now())
		if !ok {
			break
		}
		f, leader := c.doubts.join(retryKey)
		if !leader {
			select {
			case <-f.done:
				if f.sent {
					c.log.Info("a concurrent retry of this message already went out; not sending it again")
					return "", nil
				}
				continue // that retry did not send it: look again
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		fl = f
		sent, err := s.DraftSent(ctx, d.draftID, drafts.ID)
		if err != nil {
			c.log.Warn("still can't tell whether an earlier attempt of this message was sent; not sending it again yet", "err", err)
			return "", c.checkAuth(&mailflare.SubmitUnknownError{DraftID: d.draftID, Err: err})
		}
		c.doubts.remove(retryKey)
		if sent {
			wentOut = true
			c.log.Info("the client retried a message Mailflare had already sent; not sending it again", "draft", d.draftID)
			return "", nil
		}
		s.RemoveDraft(ctx, d.draftID)
	}
	id, err := s.Submit(ctx, drafts.ID, raw)
	if err != nil {
		var unknown *mailflare.SubmitUnknownError
		if errors.As(err, &unknown) && retryKey != "" {
			c.doubts.add(retryKey, unknown.DraftID, c.now())
		}
		return "", c.checkAuth(err)
	}
	wentOut = true
	if id != "" {
		c.sent.add(&pendingSent{messageID: messageID, emailID: id, raw: raw, at: c.now()})
	}
	return id, nil
}
