package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	mrand "math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

// Crash tests: the real bridge binary (this test binary re-run as main) is killed with
// SIGKILL at points of the sync, then started again on the same data directory. gluon's
// database, its message store and the bridge's sync state are then whatever the kill
// left on disk. After the restarts every message must be there exactly once, and
// messages a client has seen keep their UIDs.

func TestMain(m *testing.M) {
	if os.Getenv("BRIDGE_TEST_RUN_MAIN") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type crashEnv struct {
	t    *testing.T
	f    *mailflaretest.Server
	dir  string
	env  []string
	addr string // IMAPS
	cmd  *exec.Cmd
	logs *os.File
}

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func writePEM(t *testing.T, path, typ string, der []byte) {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newCrashEnv(t *testing.T, f *mailflaretest.Server) *crashEnv {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("needs SSL_CERT_FILE support (Linux) to trust the fake Mailflare")
	}
	if testing.Short() {
		t.Skip("starts the bridge binary repeatedly")
	}
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	writePEM(t, filepath.Join(dir, "mailflare.pem"), "CERTIFICATE", f.Certificate().Raw)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "bridge.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kder, _ := x509.MarshalECPrivateKey(key)
	writePEM(t, filepath.Join(dir, "cert.pem"), "CERTIFICATE", der)
	writePEM(t, filepath.Join(dir, "key.pem"), "EC PRIVATE KEY", kder)
	if err := os.WriteFile(filepath.Join(data, "accounts.txt"), []byte("alex@example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bridge.toml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	logs, err := os.Create(filepath.Join(dir, "bridge.log"))
	if err != nil {
		t.Fatal(err)
	}
	e := &crashEnv{t: t, f: f, dir: dir, logs: logs, addr: freePort(t)}
	e.env = append(os.Environ(),
		"BRIDGE_TEST_RUN_MAIN=1",
		"BRIDGE_CONFIG="+filepath.Join(dir, "bridge.toml"),
		"SSL_CERT_FILE="+filepath.Join(dir, "mailflare.pem"),
		"MAILFLARE_URL="+f.URL,
		"BRIDGE_DATA_DIR="+data,
		"BRIDGE_TLS_CERT="+filepath.Join(dir, "cert.pem"),
		"BRIDGE_TLS_KEY="+filepath.Join(dir, "key.pem"),
		"BRIDGE_IMAP_ADDR="+e.addr,
		"BRIDGE_IMAP_STARTTLS_ADDR="+freePort(t),
		"BRIDGE_SMTPS_ADDR=off",
		"BRIDGE_SMTP_ADDR=off",
		"BRIDGE_HEALTH_ADDR="+freePort(t),
		"BRIDGE_POLL_INTERVAL=5s",
		"BRIDGE_LOG_LEVEL=debug",
		"BRIDGE_IMAP_TRACE="+os.Getenv("CRASH_TRACE"),
	)
	t.Cleanup(func() {
		e.kill()
		logs.Close()
		if t.Failed() {
			b, _ := os.ReadFile(logs.Name())
			if keep := os.Getenv("CRASH_LOG"); keep != "" {
				_ = os.WriteFile(keep, b, 0o600)
			}
			if len(b) > 8000 {
				b = b[len(b)-8000:]
			}
			t.Logf("bridge log (tail):\n%s", b)
		}
	})
	return e
}

// start runs the bridge and waits until it accepts IMAPS connections.
func (e *crashEnv) start() {
	e.t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = e.env
	cmd.Stdout, cmd.Stderr = e.logs, e.logs
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	e.cmd = cmd
	deadline := time.Now().Add(20 * time.Second)
	for {
		c, err := tls.Dial("tcp", e.addr, &tls.Config{InsecureSkipVerify: true})
		if err == nil {
			c.Close()
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("bridge did not start: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// kill sends SIGKILL: no shutdown code runs.
func (e *crashEnv) kill() {
	if e.cmd == nil {
		return
	}
	_ = e.cmd.Process.Signal(syscall.SIGKILL)
	_ = e.cmd.Wait()
	e.cmd = nil
}

// loginAsync starts a login, which starts the sync (and waits for the first one).
func (e *crashEnv) loginAsync() {
	go func() {
		c, err := e.dial()
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.Login("alex@example.com", "pw").Wait()
	}()
}

func (e *crashEnv) dial() (*imapclient.Client, error) {
	return imapclient.DialTLS(e.addr, &imapclient.Options{TLSConfig: &tls.Config{InsecureSkipVerify: true}})
}

type inbox struct {
	validity uint32
	uids     map[string]imap.UID // Message-ID -> UID
	dups     []string
	n        int
}

func (e *crashEnv) inbox() inbox {
	e.t.Helper()
	c, err := e.dial()
	if err != nil {
		e.t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	if err := c.Login("alex@example.com", "pw").Wait(); err != nil {
		e.t.Fatalf("login: %v", err)
	}
	sel, err := c.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		e.t.Fatalf("select: %v", err)
	}
	v := inbox{validity: sel.UIDValidity, uids: map[string]imap.UID{}, n: int(sel.NumMessages)}
	if sel.NumMessages == 0 {
		return v
	}
	var all imap.SeqSet
	all.AddRange(1, 0) // 1:*
	msgs, err := c.Fetch(all, &imap.FetchOptions{UID: true, Envelope: true}).Collect()
	if err != nil {
		e.t.Fatalf("fetch: %v", err)
	}
	if len(msgs) != v.n {
		e.t.Fatalf("SELECT says %d messages, FETCH returned %d", v.n, len(msgs))
	}
	for _, m := range msgs {
		id := m.Envelope.MessageID
		if _, dup := v.uids[id]; dup {
			v.dups = append(v.dups, id)
		}
		v.uids[id] = m.UID
	}
	return v
}

// waitInbox waits until the client sees want messages.
func (e *crashEnv) waitInbox(want int) inbox {
	e.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		v := e.inbox()
		if v.n >= want || time.Now().After(deadline) {
			return v
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func deliver(f *mailflaretest.Server, from, n int) {
	for i := from; i < from+n; i++ {
		f.Deliver("1-inbox", fmt.Appendf(nil, "From: far@example.org\r\nTo: alex@example.com\r\nSubject: m%d\r\nMessage-ID: <m%d@crash.test>\r\nDate: Mon, 1 Jun 2026 10:00:00 +0000\r\n\r\nbody %d\r\n", i, i, i))
	}
}

func checkInbox(t *testing.T, v inbox, want int, before map[string]imap.UID, validity uint32) {
	t.Helper()
	if v.n != want || len(v.uids) != want || len(v.dups) != 0 {
		t.Fatalf("INBOX: %d messages, %d distinct, dups %v; want %d", v.n, len(v.uids), v.dups, want)
	}
	if validity != 0 && v.validity != validity {
		t.Fatalf("UIDVALIDITY %d -> %d", validity, v.validity)
	}
	for id, uid := range before {
		if v.uids[id] != uid {
			t.Fatalf("%s: UID %d -> %d", id, uid, v.uids[id])
		}
	}
}

func TestKillDuringSync(t *testing.T) {
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	defer f.Close()
	deliver(f, 0, 300)
	e := newCrashEnv(t, f)

	// 1. Killed during the first sync, at fixed points: downloads held at a gate, so
	// what came before was applied (or half-applied in its batch of 50).
	for _, nth := range []int{1, 120, 75} {
		g := mailflaretest.NewGate()
		f.Inject(mailflaretest.Fault{Op: "download", Nth: nth, Times: -1, Gate: g})
		e.start()
		e.loginAsync()
		select {
		case <-g.Reached():
		case <-time.After(20 * time.Second):
			t.Fatalf("download %d never reached", nth)
		}
		e.kill()
		f.ClearFaults()
	}
	// 2. Killed at random moments: in a gluon write, a state file write, anywhere.
	rng := mrand.New(mrand.NewPCG(1, 2))
	for range 6 {
		e.start()
		e.loginAsync()
		time.Sleep(time.Duration(rng.IntN(60)) * time.Millisecond)
		e.kill()
	}
	// 3. A clean run finishes the sync: every message exactly once.
	e.start()
	first := e.waitInbox(300)
	checkInbox(t, first, 300, nil, 0)

	// 4. Killed while a poll applies new mail: old UIDs stay, new mail arrives once.
	deliver(f, 300, 100)
	g := mailflaretest.NewGate()
	f.Inject(mailflaretest.Fault{Op: "download", Nth: 40, Times: -1, Gate: g})
	select {
	case <-g.Reached(): // the next 5 s poll
	case <-time.After(20 * time.Second):
		t.Fatal("the poll never downloaded")
	}
	e.kill()
	f.ClearFaults()
	e.start()
	e.loginAsync()
	second := e.waitInbox(400)
	checkInbox(t, second, 400, first.uids, first.validity)

	// 5. Killed while idle: nothing is downloaded again, nothing changes.
	e.kill()
	downloads := f.DownloadCount()
	e.start()
	third := e.inbox()
	checkInbox(t, third, 400, second.uids, first.validity)
	if n := f.DownloadCount() - downloads; n > 0 {
		t.Errorf("%d messages downloaded again after a kill while idle", n)
	}
	if b, _ := os.ReadFile(e.logs.Name()); bytes.Contains(b, []byte("gluon had no database")) {
		t.Error("a kill lost gluon's database (full resync with new UIDs)")
	}
}

// Killed between Mailflare applying a client's write and the bridge recording it: a
// MOVE whose Email/set committed, and a draft whose Email/import committed. After the
// restart each message is in one place, once.
func TestKillDuringClientWrites(t *testing.T) {
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	defer f.Close()
	deliver(f, 0, 5)
	e := newCrashEnv(t, f)
	e.start()
	checkInbox(t, e.waitInbox(5), 5, nil, 0)

	write := func(op string, do func(c *imapclient.Client) error) {
		t.Helper()
		g := mailflaretest.NewGate()
		f.Inject(mailflaretest.Fault{Op: op, Phase: mailflaretest.AfterCommit, Gate: g})
		c, err := e.dial()
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if err := c.Login("alex@example.com", "pw").Wait(); err != nil {
			t.Fatal(err)
		}
		go do(c)
		select {
		case <-g.Reached():
		case <-time.After(20 * time.Second):
			t.Fatalf("%s never reached Mailflare", op)
		}
		e.kill() // Mailflare has the change; the bridge never heard back
		f.ClearFaults()
		e.start()
	}
	write("Email/set", func(c *imapclient.Client) error {
		if _, err := c.Select("INBOX", nil).Wait(); err != nil {
			return err
		}
		_, err := c.Move(imap.SeqSetNum(1, 2), "Archive").Wait()
		return err
	})
	draft := []byte("From: alex@example.com\r\nTo: pat@example.org\r\nSubject: draft\r\nMessage-ID: <d1@crash.test>\r\nDate: Mon, 1 Jun 2026 10:00:00 +0000\r\n\r\nwip\r\n")
	write("Email/import", func(c *imapclient.Client) error {
		a := c.Append("Drafts", int64(len(draft)), &imap.AppendOptions{Flags: []imap.Flag{imap.FlagDraft}})
		a.Write(draft)
		a.Close()
		_, err := a.Wait()
		return err
	})

	count := func(c *imapclient.Client, mbox string) (int, []string) {
		sel, err := c.Select(mbox, &imap.SelectOptions{ReadOnly: true}).Wait()
		if err != nil {
			t.Fatal(err)
		}
		if sel.NumMessages == 0 {
			return 0, nil
		}
		var all imap.SeqSet
		all.AddRange(1, 0)
		msgs, err := c.Fetch(all, &imap.FetchOptions{Envelope: true}).Collect()
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, m := range msgs {
			ids = append(ids, m.Envelope.MessageID)
		}
		return len(msgs), ids
	}
	c, err := e.dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Login("alex@example.com", "pw").Wait(); err != nil {
		t.Fatal(err)
	}
	// The restarted bridge learns the committed writes from Mailflare's change log.
	deadline := time.Now().Add(30 * time.Second)
	for {
		in, _ := count(c, "INBOX")
		ar, _ := count(c, "Archive")
		dr, ids := count(c, "Drafts")
		if in == 3 && ar == 2 && dr == 1 && ids[0] == "d1@crash.test" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("INBOX %d, Archive %d, Drafts %d %v; want 3, 2, 1 (Mailflare: %d, %d, %d)", in, ar, dr, ids,
				len(f.EmailIDs("1-inbox")), len(f.EmailIDs("1-archive")), len(f.EmailIDs("1-drafts")))
		}
		time.Sleep(200 * time.Millisecond)
	}
	if n := len(f.EmailIDs("1-drafts")); n != 1 {
		t.Fatalf("Mailflare has %d drafts", n)
	}
}
