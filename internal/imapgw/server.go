package imapgw

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ProtonMail/gluon"
	"github.com/ProtonMail/gluon/events"
	"github.com/sirupsen/logrus"

	"mailflare-imap-bridge/internal/accounts"
	"mailflare-imap-bridge/internal/fsutil"
)

// ServerOptions configure the IMAP server.
type ServerOptions struct {
	DataDir      string
	MailflareURL string
	PollInterval time.Duration
	TLS          *tls.Config  // offered via STARTTLS on plain listeners
	HTTP         *http.Client // for Mailflare; nil: default
	Log          *slog.Logger
	// WireLog, if set, receives the raw IMAP traffic (debugging only: it includes
	// message contents; credentials are not redacted by gluon).
	WireLog io.Writer
	// RemovalGrace is how long an address must stay off the list before its local data is
	// deleted. A slip in the config (an emptied list, a file that didn't mount) is then
	// corrected before anything is lost; 0 deletes at once.
	RemovalGrace time.Duration
}

// Server is gluon plus one connector per served address.
type Server struct {
	opts     ServerOptions
	gluon    *gluon.Server
	registry *accounts.Registry
	key      []byte
	log      *slog.Logger

	mu       sync.Mutex
	accounts map[string]*account
	wg       sync.WaitGroup

	desired []string             // the list last passed to SetAccounts
	absent  map[string]time.Time // address -> when it first went missing from the list
	timer   *time.Timer
	ctx     context.Context
	now     func() time.Time

	sessMu   sync.Mutex
	sessions map[string]map[int]bool // gluon user id -> logged-in IMAP session ids
	gate     *gate                   // limits for connections that have not logged in
}

type account struct {
	userID string
	conn   *Connector
	cancel context.CancelFunc
	done   chan struct{} // closed when the sync goroutine has returned
}

func NewServer(opts ServerOptions) (*Server, error) {
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	logrus.SetLevel(logrus.WarnLevel) // gluon's logger
	logrus.SetFormatter(&logrus.JSONFormatter{})
	if err := os.MkdirAll(filepath.Join(opts.DataDir, "sync"), 0o700); err != nil {
		return nil, err
	}
	key, err := storeKey(filepath.Join(opts.DataDir, "store.key"))
	if err != nil {
		return nil, err
	}
	reg, err := accounts.OpenRegistry(filepath.Join(opts.DataDir, "registry.json"))
	if err != nil {
		return nil, err
	}
	gopts := []gluon.Option{
		gluon.WithDataDir(filepath.Join(opts.DataDir, "gluon", "store")),
		gluon.WithDatabaseDir(filepath.Join(opts.DataDir, "gluon", "db")),
		// gluon's lockout is server-wide (3 failures by anyone block every login);
		// the connectors limit failures per address instead.
		gluon.WithLoginJailTime(0),
	}
	if opts.TLS != nil {
		gopts = append(gopts, gluon.WithTLS(opts.TLS))
	}
	if opts.WireLog != nil {
		gopts = append(gopts, gluon.WithLogger(opts.WireLog, opts.WireLog))
	}
	g, err := gluon.New(gopts...)
	if err != nil {
		return nil, err
	}
	s := &Server{opts: opts, gluon: g, registry: reg, key: key, log: opts.Log, accounts: map[string]*account{}, absent: map[string]time.Time{}, now: time.Now,
		sessions: map[string]map[int]bool{}, gate: newGate()}
	go s.trackSessions(g.AddWatcher(events.SessionAdded{}, events.Login{}, events.SessionRemoved{}))
	return s, nil
}

// trackSessions keeps the list of IMAP sessions logged in to each user, so they can be
// ended when Mailflare rejects the account's app password.
func (s *Server) trackSessions(ch <-chan events.Event) {
	for ev := range ch {
		s.sessMu.Lock()
		switch ev := ev.(type) {
		case events.SessionAdded:
			s.gate.sessionAdded(ev.SessionID, ev.RemoteAddr.String())
		case events.Login:
			s.gate.loggedIn(ev.SessionID)
			if s.sessions[ev.UserID] == nil {
				s.sessions[ev.UserID] = map[int]bool{}
			}
			s.sessions[ev.UserID][ev.SessionID] = true
			go s.checkLogin(ev.UserID, ev.SessionID)
		case events.SessionRemoved:
			s.gate.sessionRemoved(ev.SessionID)
			for _, ids := range s.sessions {
				delete(ids, ev.SessionID)
			}
		}
		s.sessMu.Unlock()
	}
}

// checkLogin ends a session that logged in just before its password was dropped: the
// login event can arrive after dropSessions already ran.
func (s *Server) checkLogin(userID string, sessionID int) {
	s.mu.Lock()
	var conn *Connector
	for _, a := range s.accounts {
		if a.userID == userID {
			conn = a.conn
		}
	}
	s.mu.Unlock()
	if conn == nil {
		return
	}
	if _, err := conn.Store(); err != nil {
		_ = s.gluon.CloseSessionByID(sessionID, "Mailflare rejected the app password; log in again")
	}
}

// dropSessions ends every IMAP session logged in to userID, with a BYE (on
// a 401 the sessions that used the old app password must not keep reading the cache).
func (s *Server) dropSessions(userID, reason string) {
	s.sessMu.Lock()
	var ids []int
	for id := range s.sessions[userID] {
		ids = append(ids, id)
	}
	s.sessMu.Unlock()
	for _, id := range ids {
		_ = s.gluon.CloseSessionByID(id, reason)
	}
	if len(ids) > 0 {
		s.log.Warn("ended IMAP sessions: Mailflare rejected the app password", "sessions", len(ids))
	}
}

// storeKey returns the passphrase gluon encrypts its message store with, made once
// per bridge. It is not an app password: those rotate.
func storeKey(path string) ([]byte, error) {
	if b, err := os.ReadFile(path); err == nil {
		return []byte(strings.TrimSpace(string(b))), nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	key := hex.EncodeToString(raw)
	return []byte(key), fsutil.WriteAtomic(path, []byte(key+"\n"), 0o600)
}

// SetAccounts makes the served addresses exactly addrs: new ones are loaded (or
// added to gluon the first time). Addresses that dropped off the list keep being
// served until they have been off it for RemovalGrace; then they are removed along
// with their local cache (gluon's database and message store, the sync state, the
// registry entry). Nothing in Mailflare is touched.
func (s *Server) SetAccounts(ctx context.Context, addrs []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ctx, s.desired = ctx, slices.Clone(addrs)
	var errs []error
	for _, a := range addrs {
		delete(s.absent, a) // back on the list: the clock starts over
		if _, ok := s.accounts[a]; ok {
			continue
		}
		if err := s.addLocked(ctx, a); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", a, err))
		}
	}
	return errors.Join(append(errs, s.pruneLocked(ctx))...)
}

// pruneLocked removes the accounts that have been off the list for the grace period
// and schedules itself for the next one due.
func (s *Server) pruneLocked(ctx context.Context) error {
	// Candidates: served or registered addresses that aren't on the list.
	candidates := map[string]bool{}
	for a := range s.accounts {
		candidates[a] = true
	}
	for _, a := range s.registry.Addresses() { // includes ones removed while the bridge was down
		candidates[a] = true
	}
	var errs []error
	now := s.now()
	var next time.Time
	for a := range candidates {
		if slices.Contains(s.desired, a) {
			continue
		}
		since, ok := s.absent[a]
		if !ok {
			since = now
			s.absent[a] = now
			if g := s.opts.RemovalGrace; g > 0 {
				s.log.Warn("account is no longer listed; its local data will be deleted unless it is listed again", "account", a, "in", g.String())
			}
		}
		if due := since.Add(s.opts.RemovalGrace); due.After(now) {
			if next.IsZero() || due.Before(next) {
				next = due
			}
			continue
		}
		delete(s.absent, a)
		if err := s.removeAccountLocked(ctx, a); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", a, err))
		}
	}
	for a := range s.absent { // listed again or already gone
		if !candidates[a] {
			delete(s.absent, a)
		}
	}
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if !next.IsZero() {
		s.timer = time.AfterFunc(next.Sub(now)+time.Second, func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.ctx.Err() != nil {
				return
			}
			if err := s.pruneLocked(s.ctx); err != nil {
				s.log.Error("removing accounts", "err", err)
			}
		})
	}
	return errors.Join(errs...)
}

func (s *Server) removeAccountLocked(ctx context.Context, addr string) error {
	if _, ok := s.accounts[addr]; ok {
		return s.removeLocked(ctx, addr)
	}
	id, _ := s.registry.UserID(addr)
	s.log.Info("removing account", "account", addr)
	return s.forget(ctx, addr, id, false)
}

func (s *Server) statePath(userID string) string {
	return filepath.Join(s.opts.DataDir, "sync", userID+".json")
}

func (s *Server) addLocked(ctx context.Context, addr string) error {
	conn := New(addr, Options{MailflareURL: s.opts.MailflareURL, HTTP: s.opts.HTTP, PollInterval: s.opts.PollInterval, Log: s.log})
	var userID string // set below, before anything can call onRevoked
	conn.onRevoked = func() { go s.dropSessions(userID, "Mailflare rejected the app password; log in again") }
	userID, known := s.registry.UserID(addr)
	if known {
		isNew, err := s.gluon.LoadUser(ctx, conn, userID, s.key)
		if err != nil {
			return fmt.Errorf("gluon LoadUser: %w", err)
		}
		if isNew {
			// gluon's database was lost: our record of what it holds is wrong too.
			s.log.Warn("gluon had no database for this account; doing a full sync", "account", addr)
			if err := os.Remove(s.statePath(userID)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	} else {
		id, err := s.gluon.AddUser(ctx, conn, s.key)
		if err != nil {
			return fmt.Errorf("gluon AddUser: %w", err)
		}
		userID = id
		if err := s.registry.Set(addr, userID); err != nil {
			return err
		}
	}
	conn.opts.StatePath = s.statePath(userID)
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.accounts[addr] = &account{userID: userID, conn: conn, cancel: cancel, done: done}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer close(done)
		if err := conn.Run(runCtx); err != nil {
			s.log.Error("sync stopped", "account", addr, "err", err)
		}
	}()
	s.log.Info("serving account", "account", addr, "new", !known)
	return nil
}

func (s *Server) removeLocked(ctx context.Context, addr string) error {
	a := s.accounts[addr]
	a.conn.close()
	a.cancel()
	// Let the sync stop before its files are deleted, so it can't write them back.
	select {
	case <-a.done:
	case <-time.After(30 * time.Second):
		s.log.Warn("sync of a removed account did not stop in time", "account", addr)
	}
	delete(s.accounts, addr)
	s.log.Info("removing account and its local data (Mailflare is untouched)", "account", addr)
	return s.forget(ctx, addr, a.userID, true)
}

// forget removes an account's gluon user (with its database and cache), its sync
// state and its registry entry. A user not loaded in this run is loaded first, so
// gluon deletes its own files.
func (s *Server) forget(ctx context.Context, addr, userID string, loaded bool) error {
	if !loaded {
		if _, err := s.gluon.LoadUser(ctx, New(addr, Options{Log: s.log}), userID, s.key); err != nil {
			return fmt.Errorf("gluon LoadUser: %w", err)
		}
	}
	if err := s.gluon.RemoveUser(ctx, userID, true); err != nil {
		return fmt.Errorf("gluon RemoveUser: %w", err)
	}
	if err := os.Remove(s.statePath(userID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return s.registry.Delete(addr)
}

// Accounts lists the served addresses.
func (s *Server) Accounts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for a := range s.accounts {
		out = append(out, a)
	}
	slices.Sort(out)
	return out
}

// Connector returns the connector for addr (tests and the webhook).
func (s *Server) Connector(addr string) (*Connector, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.accounts[addr]
	if !ok {
		return nil, false
	}
	return a.conn, true
}

// Serve starts accepting IMAP connections on l in the background, until ctx ends
// or l is closed, and returns at once. Wrap l with tls.NewListener for implicit TLS
// (993); a plain l offers STARTTLS.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	err := s.gluon.Serve(ctx, s.gate.wrap(l))
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// Errors reports gluon's internal errors (to log).
func (s *Server) Errors() <-chan error { return s.gluon.GetErrorCh() }

func (s *Server) Close(ctx context.Context) error {
	s.mu.Lock()
	if s.timer != nil {
		s.timer.Stop()
	}
	for _, a := range s.accounts {
		a.cancel()
	}
	s.mu.Unlock()
	s.wg.Wait()
	return s.gluon.Close(ctx)
}

// PollAccounts asks the named accounts to check Mailflare now (the webhook calls this).
// With no recipients, or none that we serve, it asks all of them. Returns how many.
func (s *Server) PollAccounts(recipients []string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var targets []*account
	for _, r := range recipients {
		if a, ok := s.accounts[strings.ToLower(strings.TrimSpace(r))]; ok && !slices.Contains(targets, a) {
			targets = append(targets, a)
		}
	}
	if len(targets) == 0 {
		for _, a := range s.accounts {
			targets = append(targets, a)
		}
	}
	for _, a := range targets {
		a.conn.PollNow()
	}
	return len(targets)
}
