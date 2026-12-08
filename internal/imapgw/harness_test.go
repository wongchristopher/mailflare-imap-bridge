package imapgw

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
	"mailflare-imap-bridge/internal/smtpgw"
)

// bridge is a running bridge (real gluon, connectors, IMAP and SMTP listeners) on a data
// directory that survives stop(), so a test can restart it as the process would.
type bridge struct {
	t        *testing.T
	f        *mailflaretest.Server
	dir      string
	srv      *Server
	imapAddr string
	smtpAddr string
	ctx      context.Context
	cancel   context.CancelFunc
	stopOnce sync.Once
	closers  []func()
}

// httpFor gives the fake's client a timeout, as production's jmap client has (15 s).
func httpFor(f *mailflaretest.Server) *http.Client {
	c := f.Client()
	c.Timeout = 10 * time.Second
	return c
}

func startBridge(t *testing.T, f *mailflaretest.Server, dir string, accounts ...string) *bridge {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	b := &bridge{t: t, f: f, dir: dir, ctx: ctx, cancel: cancel}
	srv, err := NewServer(ServerOptions{DataDir: dir, MailflareURL: f.URL, HTTP: httpFor(f), PollInterval: time.Hour, Log: slog.Default()})
	if err != nil {
		t.Fatal(err)
	}
	b.srv = srv
	if err := srv.SetAccounts(ctx, accounts); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b.closers = append(b.closers, func() { l.Close() })
	srv.Serve(ctx, l)
	b.imapAddr = l.Addr().String()

	cfg := testTLS(t)
	sm := smtpgw.New(smtpgw.Options{Domain: "bridge.test", TLS: cfg, Directory: func(a string) (smtpgw.Account, bool) {
		c, ok := srv.Connector(a)
		if !ok {
			return nil, false
		}
		return c, true
	}})
	sl, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatal(err)
	}
	go sm.Serve(sl)
	b.closers = append(b.closers, func() { sm.Close() })
	b.smtpAddr = sl.Addr().String()
	t.Cleanup(b.stop)
	return b
}

// stop shuts the bridge down (idempotent); the data directory stays.
func (b *bridge) stop() {
	b.stopOnce.Do(func() {
		for _, c := range slices.Backward(b.closers) {
			c()
		}
		b.cancel()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := b.srv.Close(ctx); err != nil {
			b.t.Logf("bridge close: %v", err)
		}
	})
}

func (b *bridge) conn(addr string) *Connector {
	b.t.Helper()
	c, ok := b.srv.Connector(addr)
	if !ok {
		b.t.Fatalf("%s not served", addr)
	}
	return c
}

// login verifies a password the way a client login does and waits for the first sync.
func (b *bridge) login(addr, pass string) {
	b.t.Helper()
	c := b.conn(addr)
	synced := c.Synced()
	if !c.Authorize(b.ctx, addr, []byte(pass)) {
		b.t.Fatalf("login %s refused", addr)
	}
	select {
	case <-synced:
	case <-time.After(20 * time.Second):
		b.t.Fatalf("%s: no sync after login", addr)
	}
}

// poll runs one sync pass for addr and waits for it.
func (b *bridge) poll(addr string) {
	b.t.Helper()
	c := b.conn(addr)
	synced := c.Synced()
	c.PollNow()
	select {
	case <-synced:
	case <-time.After(20 * time.Second):
		b.t.Fatalf("%s: poll did not finish", addr)
	}
}

type imapEvents struct {
	mu      sync.Mutex
	expunge int
	exists  uint32
}

// imap dials and logs in; the client is closed at cleanup.
func (b *bridge) imap(addr, pass string) *imapclient.Client {
	b.t.Helper()
	cl, err := b.dialIMAP(nil)
	if err != nil {
		b.t.Fatal(err)
	}
	if err := cl.Login(addr, pass).Wait(); err != nil {
		b.t.Fatalf("IMAP login %s: %v", addr, err)
	}
	return cl
}

func (b *bridge) dialIMAP(ev *imapEvents) (*imapclient.Client, error) {
	nc, err := net.DialTimeout("tcp", b.imapAddr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	var opts *imapclient.Options
	if ev != nil {
		opts = &imapclient.Options{UnilateralDataHandler: &imapclient.UnilateralDataHandler{
			Expunge: func(uint32) { ev.mu.Lock(); ev.expunge++; ev.mu.Unlock() },
			Mailbox: func(d *imapclient.UnilateralDataMailbox) {
				if d.NumMessages != nil {
					ev.mu.Lock()
					ev.exists = *d.NumMessages
					ev.mu.Unlock()
				}
			},
		}}
	}
	cl := imapclient.New(nc, opts)
	b.t.Cleanup(func() { cl.Close() })
	return cl, nil
}

func insecureTLS() *tls.Config { return &tls.Config{InsecureSkipVerify: true} }

func (b *bridge) smtp(addr, pass string) *smtp.Client {
	b.t.Helper()
	c, err := smtp.DialTLS(b.smtpAddr, insecureTLS())
	if err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { c.Close() })
	if err := c.Auth(sasl.NewPlainClient("", addr, pass)); err != nil {
		b.t.Fatalf("SMTP AUTH %s: %v", addr, err)
	}
	return c
}

// mailboxView is what an IMAP client sees in one mailbox.
type mailboxView struct {
	uidValidity uint32
	byMsgID     map[string]imap.UID // Message-ID header -> UID
	uids        []imap.UID
	dups        []string // Message-IDs seen more than once
	bodies      map[string][]byte
	flags       map[string][]imap.Flag
}

// view selects a mailbox read-only and fetches every message's UID, envelope and flags
// (and the full body if withBody).
func view(t *testing.T, cl *imapclient.Client, mailbox string, withBody bool) mailboxView {
	t.Helper()
	sel, err := cl.Select(mailbox, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		t.Fatalf("select %s: %v", mailbox, err)
	}
	v := mailboxView{uidValidity: sel.UIDValidity, byMsgID: map[string]imap.UID{}, bodies: map[string][]byte{}, flags: map[string][]imap.Flag{}}
	if sel.NumMessages == 0 {
		return v
	}
	sec := &imap.FetchItemBodySection{Peek: true}
	opts := &imap.FetchOptions{UID: true, Envelope: true, Flags: true}
	if withBody {
		opts.BodySection = []*imap.FetchItemBodySection{sec}
	}
	var all imap.SeqSet
	all.AddRange(1, 0)
	msgs, err := cl.Fetch(all, opts).Collect()
	if err != nil {
		t.Fatalf("fetch %s: %v", mailbox, err)
	}
	for _, m := range msgs {
		id := m.Envelope.MessageID
		if _, dup := v.byMsgID[id]; dup {
			v.dups = append(v.dups, id)
		}
		v.byMsgID[id] = m.UID
		v.uids = append(v.uids, m.UID)
		v.flags[id] = m.Flags
		if withBody {
			v.bodies[id] = m.FindBodySection(sec)
		}
	}
	return v
}

func msg(i int, to string) []byte {
	return fmt.Appendf(nil, "From: sender%d@example.org\r\nTo: %s\r\nSubject: message %d\r\nMessage-ID: <m%d@example.org>\r\nDate: Mon, 1 Jun 2026 10:00:00 +0000\r\n\r\nbody %d\r\n", i, to, i, i, i)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func recv[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
	var zero T
	return zero
}

// lockedWriter serialises writes from many goroutines (log capture).
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
