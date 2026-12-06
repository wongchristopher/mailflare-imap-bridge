package imapgw

import (
	"context"
	"io/fs"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

func filesFor(t *testing.T, dir, id string) (n int) {
	t.Helper()
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && strings.Contains(p, id) {
			n++
		}
		return nil
	})
	return n
}

var closers = map[*Server]func(){}

func newRemovalServer(t *testing.T, grace time.Duration) (*Server, string, *mailflaretest.Server, context.Context) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f := mailflaretest.New("pw", "Alex <alex@example.com>", "Pat <pat@example.com>")
	t.Cleanup(f.Close)
	f.Deliver("1-inbox", []byte("Subject: hi\r\n\r\nx\r\n"))
	dir := t.TempDir()
	srv, err := NewServer(ServerOptions{DataDir: dir, MailflareURL: f.URL, HTTP: f.Client(), PollInterval: time.Hour, Log: slog.Default(), RemovalGrace: grace})
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	closeOnce := func() { once.Do(func() { srv.Close(context.Background()) }) }
	t.Cleanup(closeOnce)
	closers[srv] = closeOnce
	return srv, dir, f, ctx
}

// Removing an address deletes everything the bridge keeps for it, and only for it.
func TestRemovalDeletesLocalData(t *testing.T) {
	srv, dir, _, ctx := newRemovalServer(t, 0)
	if err := srv.SetAccounts(ctx, []string{"alex@example.com", "pat@example.com"}); err != nil {
		t.Fatal(err)
	}
	conn, _ := srv.Connector("alex@example.com")
	synced := conn.Synced()
	if !conn.Authorize(ctx, "alex@example.com", []byte("pw")) {
		t.Fatal("login refused")
	}
	<-synced // a synced account has a sync state file and gluon data
	alex, _ := srv.registry.UserID("alex@example.com")
	pat, _ := srv.registry.UserID("pat@example.com")
	if filesFor(t, dir, alex) == 0 {
		t.Fatal("expected local data for the account before removal")
	}

	if err := srv.SetAccounts(ctx, []string{"pat@example.com"}); err != nil {
		t.Fatal(err)
	}
	if n := filesFor(t, dir, alex); n != 0 {
		t.Fatalf("%d files left for the removed account", n)
	}
	if _, ok := srv.registry.UserID("alex@example.com"); ok {
		t.Fatal("registry still has the removed account")
	}
	if _, ok := srv.Connector("alex@example.com"); ok {
		t.Fatal("removed account still served")
	}
	if _, ok := srv.registry.UserID("pat@example.com"); !ok || pat == "" {
		t.Fatal("the other account was affected")
	}
}

// With a grace period the account keeps being served, listing it again cancels the removal, and
// otherwise it is removed on its own once the time is up.
func TestRemovalGracePeriod(t *testing.T) {
	srv, dir, _, ctx := newRemovalServer(t, 400*time.Millisecond)
	if err := srv.SetAccounts(ctx, []string{"alex@example.com"}); err != nil {
		t.Fatal(err)
	}
	id, _ := srv.registry.UserID("alex@example.com")

	// Off the list: still served and still stored.
	if err := srv.SetAccounts(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := srv.Connector("alex@example.com"); !ok || filesFor(t, dir, id) == 0 {
		t.Fatal("account removed before the grace period ended")
	}
	// Listed again before the deadline: nothing is removed, ever.
	time.Sleep(150 * time.Millisecond)
	if err := srv.SetAccounts(ctx, []string{"alex@example.com"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	if _, ok := srv.Connector("alex@example.com"); !ok {
		t.Fatal("re-listed account was removed by the old timer")
	}

	// Off the list for good: removed after the grace period without another call.
	if err := srv.SetAccounts(ctx, nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		srv.mu.Lock()
		_, still := srv.accounts["alex@example.com"]
		srv.mu.Unlock()
		if !still {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not removed after the grace period")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if n := filesFor(t, dir, id); n != 0 {
		t.Fatalf("%d files left after the grace period", n)
	}
}

// An account the registry knows from an earlier run but the new config doesn't list gets the same grace.
func TestRemovalGraceAtStartup(t *testing.T) {
	srv, dir, f, ctx := newRemovalServer(t, 400*time.Millisecond)
	if err := srv.SetAccounts(ctx, []string{"alex@example.com"}); err != nil {
		t.Fatal(err)
	}
	id, _ := srv.registry.UserID("alex@example.com")
	closers[srv]() // "the bridge stops"

	srv2, err := NewServer(ServerOptions{DataDir: dir, MailflareURL: f.URL, HTTP: f.Client(), PollInterval: time.Hour, Log: slog.Default(), RemovalGrace: 400 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer srv2.Close(context.Background())
	if err := srv2.SetAccounts(ctx, nil); err != nil { // "the config file didn't mount"
		t.Fatal(err)
	}
	if _, ok := srv2.registry.UserID("alex@example.com"); !ok || filesFor(t, dir, id) == 0 {
		t.Fatal("data deleted at startup with no grace")
	}
	if err := srv2.SetAccounts(ctx, []string{"alex@example.com"}); err != nil { // fixed in time
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	if _, ok := srv2.registry.UserID("alex@example.com"); !ok || filesFor(t, dir, id) == 0 {
		t.Fatal("data deleted although the account was listed again in time")
	}
}
