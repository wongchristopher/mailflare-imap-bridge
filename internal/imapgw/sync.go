package imapgw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/ProtonMail/gluon/imap"

	"mailflare-imap-bridge/internal/fsutil"
	"mailflare-imap-bridge/internal/jmap"
	"mailflare-imap-bridge/internal/mailflare"
)

// Sync engine. gluon holds UIDs, local flags and the message
// cache; the engine tells it what Mailflare has. Its own state (JMAP states, the
// folders and messages it has announced) is saved only after gluon applied the
// matching updates. gluon treats a re-sent create as an update and a delete of an
// unknown message as a no-op, so replaying after a crash is safe.

const (
	createBatch      = 50 // messages per MessagesCreated, so a big first sync shows up progressively
	downloadWorkers  = 3  // Mailflare allows 4 concurrent requests per client; leave one for IMAP cache misses
	maxErrorBackoff  = 5 * time.Minute
	firstErrorBackof = 5 * time.Second
)

// Flags Mailflare stores remotely, as bits in known.K.
const (
	kSeen = 1 << iota
	kFlagged
)

type known struct {
	F string `json:"f"` // JMAP mailbox id
	K uint8  `json:"k"` // kSeen | kFlagged
}

type syncState struct {
	EmailState   string            `json:"emailState"`
	MailboxState string            `json:"mailboxState"`
	Folders      map[string]Folder `json:"folders"`
	Messages     map[string]known  `json:"messages"`
}

// engine is the per-connector sync state, guarded by mu (the engine goroutine and
// gluon's flag write-through both touch Messages).
type engine struct {
	mu sync.Mutex
	st syncState
}

func (c *Connector) loadState() error {
	c.eng.mu.Lock()
	defer c.eng.mu.Unlock()
	c.eng.st = syncState{Folders: map[string]Folder{}, Messages: map[string]known{}}
	data, err := os.ReadFile(c.opts.StatePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &c.eng.st); err != nil {
		return fmt.Errorf("%s: %w", c.opts.StatePath, err)
	}
	if c.eng.st.Folders == nil {
		c.eng.st.Folders = map[string]Folder{}
	}
	if c.eng.st.Messages == nil {
		c.eng.st.Messages = map[string]known{}
	}
	return nil
}

func (c *Connector) saveState() error {
	c.eng.mu.Lock()
	data, err := json.Marshal(c.eng.st)
	c.eng.mu.Unlock()
	if err != nil {
		return err
	}
	return fsutil.WriteAtomic(c.opts.StatePath, data, 0o600)
}

// Run syncs this address until ctx ends: it waits for a verified login, does a full
// sync (first time, or when Mailflare can't give changes), then polls for changes.
// gluon must already know the user (AddUser/LoadUser) so updates get applied.
func (c *Connector) Run(ctx context.Context) error {
	if err := c.loadState(); err != nil {
		return err
	}
	backoff := firstErrorBackof
	for ctx.Err() == nil {
		// Take the login signal before checking for a login: one landing in between
		// would otherwise close the channel we are about to wait on.
		loggedIn := c.LoggedIn()
		s, err := c.Store()
		if err != nil {
			c.log.Info("waiting for a mail app to log in before syncing")
			select {
			case <-ctx.Done():
				return nil
			case <-loggedIn:
			case <-c.pollNow:
			}
			continue
		}
		c.eng.mu.Lock()
		needFull := c.eng.st.EmailState == "" || c.eng.st.MailboxState == ""
		c.eng.mu.Unlock()
		if needFull {
			err = c.fullSync(ctx, s)
		} else {
			err = c.poll(ctx, s)
		}
		switch {
		case err == nil:
			backoff = firstErrorBackof
			if ferr := c.flushSent(ctx, s); ferr != nil {
				c.log.Error("filing sent messages failed", "err", ferr)
			}
			c.markSynced()
			select {
			case <-ctx.Done():
			case <-time.After(c.opts.PollInterval):
			case <-c.pollNow:
			}
		case ctx.Err() != nil:
		case errors.Is(err, jmap.ErrUnauthorized):
			c.checkAuth(err)
		case errors.Is(err, mailflare.ErrCannotCalculateChanges):
			c.log.Warn("Mailflare can't list changes since our state; resyncing", "err", err)
			c.eng.mu.Lock()
			c.eng.st.EmailState, c.eng.st.MailboxState = "", ""
			c.eng.mu.Unlock()
		default:
			var rl *jmap.RateLimitError
			if errors.As(err, &rl) {
				c.log.Warn("Mailflare is rate limiting; waiting before the sync continues", "err", err, "in", backoff)
			} else {
				c.log.Error("sync failed; retrying", "err", err, "in", backoff)
			}
			select {
			case <-ctx.Done():
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, maxErrorBackoff)
		}
	}
	return nil
}

// PollNow asks the engine to check for changes at once (the webhook uses it).
func (c *Connector) PollNow() {
	select {
	case c.pollNow <- struct{}{}:
	default:
	}
}

// Synced returns a channel closed after the next successful sync or poll (tests).
func (c *Connector) Synced() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.synced
}

func (c *Connector) markSynced() {
	c.mu.Lock()
	defer c.mu.Unlock()
	close(c.synced)
	c.synced = make(chan struct{})
}

// apply sends updates to gluon and waits until each is applied.
func (c *Connector) apply(ctx context.Context, updates ...imap.Update) error {
	for _, u := range updates {
		select {
		case c.updates <- u:
		case <-ctx.Done():
			return ctx.Err()
		}
		if err, ok := u.WaitContext(ctx); ok && err != nil {
			return fmt.Errorf("gluon: %s: %w", u, err)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return nil
}

// fullSync lists everything and reconciles it with what gluon has been told: used
// for the first sync and when the change log can't be used. UIDVALIDITY is never
// bumped: messages keep their UIDs.
func (c *Connector) fullSync(ctx context.Context, s *mailflare.Store) error {
	start := time.Now()
	// Take the states before listing: changes made during the listing are then
	// replayed by the next poll, which is harmless.
	estate, err := s.EmailState(ctx)
	if err != nil {
		return err
	}
	folders, mstate, err := c.syncFolders(ctx, s)
	if err != nil {
		return err
	}
	where := map[string]string{} // email id -> folder id
	var order []string
	for _, f := range folders { // INBOX first: what people look at first
		ids, err := s.ListFolder(ctx, f.ID)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if _, dup := where[id]; !dup {
				where[id] = f.ID
				order = append(order, id)
			}
		}
	}
	if err := c.applyEmails(ctx, s, order, true); err != nil {
		return err
	}
	// Whatever gluon was told about and is no longer listed is gone.
	c.eng.mu.Lock()
	var gone []string
	for id := range c.eng.st.Messages {
		if _, ok := where[id]; !ok {
			gone = append(gone, id)
		}
	}
	c.eng.mu.Unlock()
	if err := c.deleteMessages(ctx, gone); err != nil {
		return err
	}
	c.eng.mu.Lock()
	c.eng.st.EmailState, c.eng.st.MailboxState = estate, mstate
	n := len(c.eng.st.Messages)
	c.eng.mu.Unlock()
	c.log.Info("full sync done", "messages", n, "folders", len(folders), "took", time.Since(start).Round(time.Millisecond))
	return c.saveState()
}

// poll applies Email/changes (paging while hasMoreChanges) and re-reads the folders
// when the Mailbox state moved.
func (c *Connector) poll(ctx context.Context, s *mailflare.Store) error {
	for {
		c.eng.mu.Lock()
		estate, mstate := c.eng.st.EmailState, c.eng.st.MailboxState
		c.eng.mu.Unlock()
		ch, err := s.Changes(ctx, estate, mstate)
		if err != nil {
			return err
		}
		if ch.MailboxChanged {
			if _, mstate, err = c.syncFolders(ctx, s); err != nil {
				return err
			}
		}
		if err := c.applyEmails(ctx, s, append(slices.Clone(ch.Email.Created), ch.Email.Updated...), false); err != nil {
			return err
		}
		if err := c.deleteMessages(ctx, ch.Email.Destroyed); err != nil {
			return err
		}
		c.eng.mu.Lock()
		c.eng.st.EmailState, c.eng.st.MailboxState = ch.Email.NewState, mstate
		c.eng.mu.Unlock()
		if err := c.saveState(); err != nil {
			return err
		}
		if !ch.Email.HasMoreChanges {
			return nil
		}
	}
}

var (
	mboxFlags     = imap.NewFlagSet(imap.FlagSeen, imap.FlagFlagged, imap.FlagDeleted, imap.FlagDraft, imap.FlagAnswered, "$Forwarded")
	mboxPermFlags = imap.NewFlagSet(imap.FlagSeen, imap.FlagFlagged, imap.FlagDeleted, imap.FlagDraft, imap.FlagAnswered, "$Forwarded", `\*`)
)

func gluonMailbox(f Folder) imap.Mailbox {
	attrs := imap.NewFlagSet()
	if f.Attr != "" {
		attrs.AddToSelf(f.Attr)
	}
	return imap.Mailbox{ID: imap.MailboxID(f.ID), Name: f.Name, Flags: mboxFlags, PermanentFlags: mboxPermFlags, Attributes: attrs}
}

// syncFolders reads the address's folders, tells gluon about new, renamed and
// removed ones, and returns them INBOX first.
func (c *Connector) syncFolders(ctx context.Context, s *mailflare.Store) ([]Folder, string, error) {
	mbs, state, err := s.Folders(ctx)
	if err != nil {
		return nil, "", err
	}
	folders := MapFolders(mbs, s.RootID())
	slices.SortStableFunc(folders, func(a, b Folder) int {
		return boolInt(b.Role == "inbox") - boolInt(a.Role == "inbox")
	})

	c.eng.mu.Lock()
	old := c.eng.st.Folders
	c.eng.mu.Unlock()
	var updates []imap.Update
	now := map[string]Folder{}
	for _, f := range folders {
		now[f.ID] = f
		if o, ok := old[f.ID]; !ok || !slices.Equal(o.Name, f.Name) || o.Attr != f.Attr {
			updates = append(updates, imap.NewMailboxUpdatedOrCreated(gluonMailbox(f)))
		}
	}
	for id := range old {
		if _, ok := now[id]; !ok {
			updates = append(updates, imap.NewMailboxDeleted(imap.MailboxID(id)))
		}
	}
	if err := c.apply(ctx, updates...); err != nil {
		return nil, "", err
	}
	c.eng.mu.Lock()
	c.eng.st.Folders = now
	c.eng.mu.Unlock()
	if len(updates) > 0 {
		c.log.Info("folders updated", "changes", len(updates), "folders", len(folders))
	}
	return folders, state, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// applyEmails fetches emails and tells gluon what changed: new messages are
// downloaded and created, moved ones moved, and flag changes sent only when \Seen or
// \Flagged really changed (gluon's flag update replaces the whole flag set, so it
// would also wipe local-only flags like \Answered).
func (c *Connector) applyEmails(ctx context.Context, s *mailflare.Store, ids []string, progress bool) error {
	if len(ids) == 0 {
		return nil
	}
	emails, _, err := s.GetEmails(ctx, ids)
	if err != nil {
		return err
	}
	c.eng.mu.Lock()
	folders := c.eng.st.Folders
	var create []jmap.Email
	var updates []imap.Update
	var gone []string
	changed := map[string]known{}
	for _, e := range emails {
		if c.sent.holds(e.ID) { // a submission waiting for the client's APPEND to Sent
			continue
		}
		k, inScope := c.knownOf(e, folders)
		old, had := c.eng.st.Messages[e.ID]
		switch {
		case !inScope && had: // moved to another address, or to a folder we don't show
			gone = append(gone, e.ID)
		case !inScope:
		case !had:
			create = append(create, e)
		case old.F != k.F:
			updates = append(updates, imap.NewMessageMailboxesUpdated(imap.MessageID(e.ID), []imap.MailboxID{imap.MailboxID(k.F)}, flagSet(k, folders)))
			changed[e.ID] = k
		case old.K != k.K:
			updates = append(updates, imap.NewMessageFlagsUpdated(imap.MessageID(e.ID), flagSet(k, folders)))
			changed[e.ID] = k
		}
	}
	c.eng.mu.Unlock()

	if err := c.apply(ctx, updates...); err != nil {
		return err
	}
	c.eng.mu.Lock()
	for id, k := range changed {
		c.eng.st.Messages[id] = k
	}
	c.eng.mu.Unlock()
	if err := c.deleteMessages(ctx, gone); err != nil {
		return err
	}
	return c.createMessages(ctx, s, create, progress, nil)
}

// flushSent shows submissions whose client never APPENDed a Sent copy in time, from
// the client's bytes. Mailflare's own rebuild stays hidden: it lacks attachments.
func (c *Connector) flushSent(ctx context.Context, s *mailflare.Store) error {
	expired := c.sent.expired(c.now())
	if len(expired) == 0 {
		return nil
	}
	sent, ok := c.folderByRole("sent")
	if !ok {
		return nil
	}
	cached := map[string][]byte{}
	var emails []jmap.Email
	c.eng.mu.Lock()
	for _, p := range expired {
		if _, had := c.eng.st.Messages[p.emailID]; had {
			continue
		}
		cached[p.emailID] = p.raw
		emails = append(emails, jmap.Email{ID: p.emailID, MailboxIDs: map[string]bool{sent.ID: true}, Keywords: map[string]bool{"$seen": true}, ReceivedAt: p.at})
	}
	c.eng.mu.Unlock()
	if len(emails) == 0 {
		return nil
	}
	c.log.Info("no APPEND to Sent from the client; filing the sent message from its own bytes", "messages", len(emails))
	return c.createMessages(ctx, s, emails, false, cached)
}

// knownOf returns the message's folder and remote flags, and whether its folder is
// one this address shows.
func (c *Connector) knownOf(e jmap.Email, folders map[string]Folder) (known, bool) {
	var k known
	for id, in := range e.MailboxIDs {
		if _, ok := folders[id]; in && ok {
			k.F = id
			break
		}
	}
	if e.Keywords["$seen"] {
		k.K |= kSeen
	}
	if e.Keywords["$flagged"] {
		k.K |= kFlagged
	}
	return k, k.F != ""
}

func flagSet(k known, folders map[string]Folder) imap.FlagSet {
	fs := imap.NewFlagSet()
	if k.K&kSeen != 0 {
		fs.AddToSelf(imap.FlagSeen)
	}
	if k.K&kFlagged != 0 {
		fs.AddToSelf(imap.FlagFlagged)
	}
	if folders[k.F].Role == "drafts" {
		fs.AddToSelf(imap.FlagDraft)
	}
	return fs
}

// createMessages downloads new messages (a few at a time) and creates them in
// batches, recording each batch once gluon has it.
func (c *Connector) createMessages(ctx context.Context, s *mailflare.Store, emails []jmap.Email, progress bool, cached map[string][]byte) error {
	for start := 0; start < len(emails); start += createBatch {
		batch := emails[start:min(start+createBatch, len(emails))]
		raws := make([][]byte, len(batch))
		errs := make([]error, len(batch))
		sem := make(chan struct{}, downloadWorkers)
		var wg sync.WaitGroup
		for i, e := range batch {
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				if raw, ok := cached[e.ID]; ok {
					raws[i] = raw
					return
				}
				raws[i], errs[i] = s.Download(ctx, e.BlobID)
			}()
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			return err
		}

		c.eng.mu.Lock()
		folders := c.eng.st.Folders
		var created []*imap.MessageCreated
		var record []jmap.Email
		for i, e := range batch {
			k, _ := c.knownOf(e, folders)
			parsed, err := imap.NewParsedMessage(raws[i])
			if err != nil {
				c.log.Error("message can't be parsed; not shown", "email", e.ID, "bytes", len(raws[i]), "err", err)
				continue
			}
			created = append(created, &imap.MessageCreated{
				Message:       imap.Message{ID: imap.MessageID(e.ID), Flags: flagSet(k, folders), Date: e.ReceivedAt},
				Literal:       raws[i],
				MailboxIDs:    []imap.MailboxID{imap.MailboxID(k.F)},
				ParsedMessage: parsed,
			})
			record = append(record, e)
		}
		c.eng.mu.Unlock()

		if err := c.apply(ctx, imap.NewMessagesCreated(true, created...)); err != nil {
			return err
		}
		c.eng.mu.Lock()
		for _, e := range record {
			c.eng.st.Messages[e.ID], _ = c.knownOf(e, folders)
		}
		c.eng.mu.Unlock()
		if progress {
			c.log.Info("sync progress", "created", start+len(batch), "of", len(emails))
			if err := c.saveState(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Connector) deleteMessages(ctx context.Context, ids []string) error {
	c.eng.mu.Lock()
	var updates []imap.Update
	var del []string
	for _, id := range ids {
		if _, ok := c.eng.st.Messages[id]; ok {
			updates = append(updates, imap.NewMessagesDeleted(imap.MessageID(id)))
			del = append(del, id)
		}
	}
	c.eng.mu.Unlock()
	if err := c.apply(ctx, updates...); err != nil {
		return err
	}
	c.eng.mu.Lock()
	for _, id := range del {
		delete(c.eng.st.Messages, id)
	}
	c.eng.mu.Unlock()
	return nil
}

// noteFlags records a \Seen/\Flagged change the client made (and Mailflare
// accepted), so the next poll doesn't send it back to gluon as a remote change.
func (c *Connector) noteFlags(ids []imap.MessageID, bit uint8, on bool) {
	c.eng.mu.Lock()
	defer c.eng.mu.Unlock()
	for _, id := range ids {
		k, ok := c.eng.st.Messages[string(id)]
		if !ok {
			continue
		}
		if on {
			k.K |= bit
		} else {
			k.K &^= bit
		}
		c.eng.st.Messages[string(id)] = k
	}
}

// folder returns an address folder by JMAP id, as last announced to gluon.
func (c *Connector) folder(id string) (Folder, bool) {
	c.eng.mu.Lock()
	defer c.eng.mu.Unlock()
	f, ok := c.eng.st.Folders[id]
	return f, ok
}

func (c *Connector) folderByRole(role string) (Folder, bool) {
	c.eng.mu.Lock()
	defer c.eng.mu.Unlock()
	for _, f := range c.eng.st.Folders {
		if f.Role == role {
			return f, true
		}
	}
	return Folder{}, false
}

// noteMoved records a move the client made (and Mailflare accepted), so the next
// poll doesn't send it back to gluon as a remote move.
func (c *Connector) noteMoved(ids []imap.MessageID, folder string) {
	c.eng.mu.Lock()
	defer c.eng.mu.Unlock()
	for _, id := range ids {
		if k, ok := c.eng.st.Messages[string(id)]; ok {
			k.F = folder
			c.eng.st.Messages[string(id)] = k
		}
	}
}

// forgetMessages drops messages gluon removed from our record of what it holds.
func (c *Connector) forgetMessages(ids []imap.MessageID) {
	c.eng.mu.Lock()
	defer c.eng.mu.Unlock()
	for _, id := range ids {
		delete(c.eng.st.Messages, string(id))
	}
}

func (c *Connector) foldersSnapshot() map[string]Folder {
	c.eng.mu.Lock()
	defer c.eng.mu.Unlock()
	out := make(map[string]Folder, len(c.eng.st.Folders))
	for k, v := range c.eng.st.Folders {
		out[k] = v
	}
	return out
}
