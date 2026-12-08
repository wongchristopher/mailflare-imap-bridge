package imapgw

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapclient"

	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

// startTLSBridge serves IMAP on a plain listener the way the bridge does on port 143.
func startTLSBridge(t *testing.T) (addr string, f *mailflaretest.Server) {
	t.Helper()
	f = mailflaretest.New("pw", "Alex <alex@example.com>")
	t.Cleanup(f.Close)
	f.Deliver("1-inbox", msg(1, "alex@example.com"))
	cfg := testTLS(t)
	srv, err := NewServer(ServerOptions{DataDir: t.TempDir(), MailflareURL: f.URL, HTTP: httpFor(f), PollInterval: time.Hour, TLS: cfg, Log: slog.Default()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close(context.Background()) })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := srv.SetAccounts(ctx, []string{"alex@example.com"}); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	srv.Serve(ctx, RequireSTARTTLS(l, cfg))
	return l.Addr().String(), f
}

// On the STARTTLS port a password must never be accepted in the clear: the server says
// LOGINDISABLED and refuses LOGIN/AUTHENTICATE before STARTTLS, without asking Mailflare.
func TestPlaintextLoginRefused(t *testing.T) {
	addr, f := startTLSBridge(t)
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	r := bufio.NewReader(conn)
	greeting, _ := r.ReadString('\n')
	if !strings.Contains(greeting, "LOGINDISABLED") || !strings.Contains(greeting, "STARTTLS") {
		t.Errorf("greeting %q", greeting)
	}
	io.WriteString(conn, "a1 CAPABILITY\r\n")
	caps, _ := r.ReadString('\n')
	r.ReadString('\n')
	if !strings.Contains(caps, "LOGINDISABLED") || strings.Contains(caps, "AUTH=") {
		t.Errorf("capabilities before STARTTLS: %q", caps)
	}
	calls := f.CallCount("Mailbox/get")
	io.WriteString(conn, "a2 LOGIN alex@example.com pw\r\n")
	resp, _ := r.ReadString('\n')
	if !strings.HasPrefix(resp, "a2 NO") && !strings.HasPrefix(resp, "a2 BAD") {
		t.Fatalf("plaintext LOGIN answered %q", resp)
	}
	io.WriteString(conn, "a3 AUTHENTICATE PLAIN AGNocmlzQGV4YW1wbGUuY29tAHB3\r\n")
	resp, _ = r.ReadString('\n')
	if !strings.HasPrefix(resp, "a3 NO") && !strings.HasPrefix(resp, "a3 BAD") {
		t.Fatalf("plaintext AUTHENTICATE answered %q", resp)
	}
	io.WriteString(conn, "a4 SELECT INBOX\r\n")
	resp, _ = r.ReadString('\n')
	if !strings.HasPrefix(resp, "a4 BAD") && !strings.HasPrefix(resp, "a4 NO") {
		t.Fatalf("SELECT before STARTTLS answered %q", resp)
	}
	if f.CallCount("Mailbox/get") != calls {
		t.Fatal("a plaintext password reached Mailflare")
	}
}

// Commands sent after STARTTLS in the same plaintext packet must not run inside the
// TLS session (STARTTLS command injection).
func TestSTARTTLSInjectionRefused(t *testing.T) {
	addr, _ := startTLSBridge(t)
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	r := bufio.NewReader(conn)
	r.ReadString('\n')
	io.WriteString(conn, "a1 STARTTLS\r\na2 LOGIN alex@example.com pw\r\n")
	// Either the server hangs up, or the TLS session that follows must not have run a2.
	line, err := r.ReadString('\n')
	if err != nil {
		return
	}
	if strings.HasPrefix(line, "a1 OK") {
		tc := tls.Client(conn, &tls.Config{InsecureSkipVerify: true})
		if err := tc.Handshake(); err != nil {
			return
		}
		tc.SetDeadline(time.Now().Add(2 * time.Second))
		got, _ := io.ReadAll(tc)
		if bytes.Contains(got, []byte("a2 OK")) {
			t.Fatal("a command injected before the TLS handshake ran inside TLS")
		}
	}
}

// With STARTTLS a normal client logs in and reads mail.
func TestSTARTTLSLoginWorks(t *testing.T) {
	addr, _ := startTLSBridge(t)
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	cl, err := imapclient.NewStartTLS(conn, &imapclient.Options{TLSConfig: &tls.Config{InsecureSkipVerify: true}})
	if err != nil {
		t.Fatalf("STARTTLS: %v", err)
	}
	defer cl.Close()
	if err := cl.Login("alex@example.com", "pw").Wait(); err != nil {
		t.Fatalf("login after STARTTLS: %v", err)
	}
	if v := view(t, cl, "INBOX", true); len(v.uids) != 1 {
		t.Fatalf("inbox %d", len(v.uids))
	}
}

// The app password never ends up in the logs, in error strings shown to clients, or in
// anything the bridge writes to disk.
func TestNoCredentialLeak(t *testing.T) {
	const secret = "s3cr3t-app-pass-XYZ"
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&lockedWriter{w: &logs}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	f := mailflaretest.New(secret, "Alex <alex@example.com>")
	t.Cleanup(f.Close)
	f.Deliver("1-inbox", msg(1, "alex@example.com"))
	dir := t.TempDir()
	b := startBridge(t, f, dir, "alex@example.com")
	b.login("alex@example.com", secret)
	// Wrong passwords, a revocation, failed sends: every error path that logs.
	cl, _ := b.dialIMAP(nil)
	cl.Login("alex@example.com", secret+"-wrong").Wait()
	sm := b.smtp("alex@example.com", secret)
	f.Inject(mailflaretest.Fault{Op: "EmailSubmission/set", Phase: mailflaretest.AfterCommit, Drop: true})
	f.Inject(mailflaretest.Fault{Op: "Email/get", Status: 503})
	err := sm.SendMail("alex@example.com", []string{"x@example.org"}, strings.NewReader("From: alex@example.com\r\nTo: x@example.org\r\n\r\nx\r\n"))
	if err != nil && strings.Contains(err.Error(), secret) {
		t.Fatal("password in an SMTP reply")
	}
	f.RevokeAll()
	b.conn("alex@example.com").PollNow()
	waitFor(t, "revocation", func() bool { _, err := b.conn("alex@example.com").Store(); return err != nil })
	b.stop()

	if strings.Contains(logs.String(), secret) {
		t.Fatal("app password in the log")
	}
	filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		data, _ := os.ReadFile(p)
		if bytes.Contains(data, []byte(secret)) {
			t.Errorf("app password stored in %s", p)
		}
		return nil
	})
}

// A client that connects to port 143 and says nothing is dropped after the timeout, and
// meanwhile other clients are served.
func TestSlowPreTLSClient(t *testing.T) {
	old := preTLSTimeout
	preTLSTimeout = 300 * time.Millisecond
	t.Cleanup(func() { preTLSTimeout = old })
	addr, _ := startTLSBridge(t)
	idle, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	cl, err := imapclient.NewStartTLS(conn, &imapclient.Options{TLSConfig: &tls.Config{InsecureSkipVerify: true}})
	if err != nil {
		t.Fatalf("another client blocked by an idle one: %v", err)
	}
	defer cl.Close()
	if err := cl.Login("alex@example.com", "pw").Wait(); err != nil {
		t.Fatal(err)
	}
	idle.SetReadDeadline(time.Now().Add(5 * time.Second))
	io.Copy(io.Discard, idle) // returns when the server hangs up
	if _, err := idle.Read(make([]byte, 1)); err == nil {
		t.Fatal("idle pre-TLS connection still open")
	}
}

// Mailflare's states going backwards (an inconsistent answer) replays changes; the
// replay must not duplicate or drop anything.
func TestStateGoesBackwards(t *testing.T) {
	b, f, ids, seen := incompleteEnv(t)
	f.Deliver("1-inbox", msg(600, "alex@example.com"))
	f.Inject(mailflaretest.Fault{Op: "Email/changes", Phase: mailflaretest.AfterCommit, Mutate: func(m string, r map[string]any) {
		if m == "Email/changes" {
			r["newState"] = "c1:1:fp"
		}
	}})
	b.poll("alex@example.com")
	f.Destroy(ids[0])
	b.poll("alex@example.com")
	b.poll("alex@example.com")
	unchanged(t, b, seen, 260)
}

// One suppressed recipient fails the whole submission (Mailflare sends all or nothing):
// a permanent error, nothing sent, no draft left behind.
func TestPartialRecipientRefused(t *testing.T) {
	b, f := submitEnv(t)
	f.Suppress("bounced@example.org")
	sm := b.smtp("alex@example.com", "pw")
	raw := "From: alex@example.com\r\nTo: ok1@example.org, bounced@example.org\r\nCc: ok2@example.org\r\nSubject: x\r\n\r\nx\r\n"
	err := sm.SendMail("alex@example.com", []string{"ok1@example.org", "bounced@example.org", "ok2@example.org"}, strings.NewReader(raw))
	if codeOf(err) != 550 {
		t.Fatalf("got %v, want 550", err)
	}
	if len(f.Submissions()) != 0 || len(f.EmailIDs("1-drafts")) != 0 {
		t.Fatal("something was sent or a draft was left")
	}
	b.poll("alex@example.com")
	cl := b.imap("alex@example.com", "pw")
	if v := view(t, cl, "Drafts", false); len(v.uids) != 0 {
		t.Fatal("draft visible over IMAP")
	}
}
