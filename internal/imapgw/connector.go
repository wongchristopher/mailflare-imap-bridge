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
	loggedIn chan struct{} // closed-and-replaced signal for the sync engine
	synced   chan struct{} // closed-and-replaced after each successful sync
	pollNow  chan struct{}
	eng      engine
	sent     sentTracker
	now      func() time.Time
	open     func(ctx context.Context, password string) (*mailflare.Store, error)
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
		synced:   make(chan struct{}),
		pollNow:  make(chan struct{}, 1),
		now:      time.Now,
	}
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

// Forget drops the app password after Mailflare rejected it (revoked, or the account
// password changed). The next login has to verify again.
func (c *Connector) Forget() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.store = nil
	c.pwHash = [sha256.Size]byte{}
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

	c.mu.Lock()
	if c.store != nil && subtle.ConstantTimeCompare(hash[:], c.pwHash[:]) == 1 {
		c.mu.Unlock()
		return true
	}
	now := c.now()
	recent := c.failures[:0]
	for _, t := range c.failures {
		if now.Sub(t) < failureWindow {
			recent = append(recent, t)
		}
	}
	c.failures = recent
	if len(recent) >= maxFailures {
		c.mu.Unlock()
		c.log.Warn("login refused: too many failures", "window", failureWindow)
		return false
	}
	c.mu.Unlock()

	vctx, cancel := context.WithTimeout(ctx, verifyTimeout)
	defer cancel()
	store, err := c.open(vctx, pw)

	c.mu.Lock()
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
	synced := c.synced
	close(c.loggedIn)
	c.loggedIn = make(chan struct{})
	c.mu.Unlock()
	c.log.Info("login verified with Mailflare")
	if fresh {
		select {
		case <-synced:
		case <-time.After(c.opts.firstSyncWait()):
			c.log.Warn("first sync still running; letting the login through")
		case <-ctx.Done():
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
		c.log.Warn("Mailflare rejected the app password; waiting for a new login")
		c.Forget()
	}
	return err
}

func (c *Connector) MarkMessagesSeen(ctx context.Context, _ connector.IMAPStateWrite, ids []imap.MessageID, seen bool) error {
	return c.setKeyword(ctx, ids, "$seen", kSeen, seen)
}

func (c *Connector) MarkMessagesFlagged(ctx context.Context, _ connector.IMAPStateWrite, ids []imap.MessageID, flagged bool) error {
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
func (c *Connector) CreateMailbox(ctx context.Context, _ connector.IMAPStateWrite, name []string) (imap.Mailbox, error) {
	s, err := c.Store()
	if err != nil {
		return imap.Mailbox{}, err
	}
	if len(name) != 1 || IsReserved(name[0]) || strings.Contains(name[0], Delimiter) {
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

// UpdateMailboxName renames a user folder. System folders are fixed.
func (c *Connector) UpdateMailboxName(ctx context.Context, _ connector.IMAPStateWrite, id imap.MailboxID, newName []string) error {
	s, err := c.Store()
	if err != nil {
		return err
	}
	f, ok := c.folder(string(id))
	if !ok || f.Role != "" || len(newName) != 1 || IsReserved(newName[0]) || strings.Contains(newName[0], Delimiter) {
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
func (c *Connector) DeleteMailbox(ctx context.Context, _ connector.IMAPStateWrite, id imap.MailboxID) error {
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
func (c *Connector) CreateMessage(ctx context.Context, _ connector.IMAPStateWrite, mbox imap.MailboxID, literal []byte, flags imap.FlagSet, date time.Time) (imap.Message, []byte, error) {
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
	c.eng.mu.Unlock()
	if date.IsZero() {
		date = c.now()
	}
	return imap.Message{ID: imap.MessageID(id), Flags: flagSet(k, c.foldersSnapshot()), Date: date}, literal, nil
}

// AddMessagesToMailbox is COPY: a Mailflare message lives in exactly one folder, so a
// copy can't be real. Refused.
func (c *Connector) AddMessagesToMailbox(context.Context, connector.IMAPStateWrite, []imap.MessageID, imap.MailboxID) error {
	return connector.ErrOperationNotAllowed
}

// MoveMessages moves emails to another folder. Mailflare keeps the email ID, so the
// message keeps its identity; returning true tells gluon the move is done remotely.
func (c *Connector) MoveMessages(ctx context.Context, _ connector.IMAPStateWrite, ids []imap.MessageID, from, to imap.MailboxID) (bool, error) {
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
func (c *Connector) RemoveMessagesFromMailbox(ctx context.Context, _ connector.IMAPStateWrite, ids []imap.MessageID, mbox imap.MailboxID) error {
	s, err := c.Store()
	if err != nil {
		return err
	}
	from, ok := c.folder(string(mbox))
	if !ok {
		return connector.ErrOperationNotAllowed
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
	var me *jmap.MethodError
	if errors.As(err, &me) {
		c.log.Info("Mailflare refused "+what, "err", err)
		return connector.ErrOperationNotAllowed
	}
	c.log.Error(what+" failed", "err", err)
	return err
}

var _ connector.Connector = (*Connector)(nil)

// ErrNotReady means the first sync hasn't announced the folders yet.
var ErrNotReady = errors.New("imapgw: folders not synced yet")

// Submit sends a prepared message as this address (SMTP DATA) and returns the ID of
// the Sent email Mailflare filed.
func (c *Connector) Submit(ctx context.Context, raw []byte, messageID string) (string, error) {
	s, err := c.Store()
	if err != nil {
		return "", err
	}
	drafts, ok := c.folderByRole("drafts")
	if !ok {
		return "", ErrNotReady
	}
	id, err := s.Submit(ctx, drafts.ID, raw)
	if err != nil {
		return "", c.checkAuth(err)
	}
	c.sent.add(&pendingSent{messageID: messageID, emailID: id, raw: raw, at: c.now()})
	return id, nil
}
