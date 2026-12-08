// bridge is the IMAP and SMTP submission front end for Mailflare.
//
// It serves the addresses in the accounts file through gluon (IMAP) and go-smtp;
// mail apps log in with the address and a Mailflare app password, which is checked
// with Mailflare and kept only in memory. Flags, moves, folders and drafts write
// through; sending goes through Mailflare's EmailSubmission.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"mailflare-imap-bridge/internal/accounts"
	"mailflare-imap-bridge/internal/acmecert"
	"mailflare-imap-bridge/internal/config"
	"mailflare-imap-bridge/internal/imapgw"
	"mailflare-imap-bridge/internal/logfile"
	"mailflare-imap-bridge/internal/netlimit"
	"mailflare-imap-bridge/internal/smtpgw"
	"mailflare-imap-bridge/internal/tlsfiles"
	"mailflare-imap-bridge/internal/webhook"
)

var version = "dev" // set with -ldflags "-X main.version=..."

// Per-IP connection cap: mail apps open a handful of connections per account and
// reconnect now and then; a few accounts on one phone stay far below this.
const (
	connPerIP     = 60
	connPerWindow = time.Minute
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "accounts" {
		os.Exit(accountsCmd(os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "config" {
		os.Exit(configCmd(os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "webhook" {
		os.Exit(webhookCmd(os.Stdout))
	}
	cfg, err := config.FromEnv()
	if err != nil {
		slog.Error("config", "err", err)
		os.Exit(2)
	}
	var logOut io.Writer = os.Stdout
	if cfg.LogFile != "" {
		if lf, err := logfile.Open(cfg.LogFile, 5<<20); err != nil {
			fmt.Fprintln(os.Stderr, "log_file not used:", err)
		} else {
			defer lf.Close()
			logOut = io.MultiWriter(os.Stdout, lf)
		}
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(logOut, &slog.HandlerOptions{Level: level(cfg.LogLevel)})))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cfg); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
	slog.Info("stopped")
}

func run(ctx context.Context, cfg config.Config) error {
	slog.Info("starting", "version", version, "mailflare", cfg.MailflareURL, "dataDir", cfg.DataDir,
		"accountsFile", cfg.AccountsFile, "imaps", cfg.IMAPAddr, "imapStarttls", cfg.IMAPStartTLSAddr, "smtps", cfg.SMTPSAddr, "smtp", cfg.SMTPAddr)

	var tlsCfg *tls.Config
	if cfg.ACMEDomain != "" {
		var err error
		tlsCfg, err = acmecert.New(ctx, acmecert.Options{
			Domain: cfg.ACMEDomain, Email: cfg.ACMEEmail, DataDir: cfg.DataDir, HTTPPort: cfg.ACMEHTTPPort,
			Staging: cfg.ACMEStaging, CA: cfg.ACMECA, CARoot: cfg.ACMECARoot, AgreeTOS: cfg.ACMEAgreeTOS,
		})
		if err != nil {
			return err
		}
		slog.Info("TLS certificate comes from ACME (HTTP-01)", "domain", cfg.ACMEDomain, "staging", cfg.ACMEStaging, "challengePort", cfg.ACMEHTTPPort)
	} else {
		certs, err := tlsfiles.New(cfg.TLSCertFile, cfg.TLSKeyFile, time.Hour)
		if err != nil {
			return fmt.Errorf("no usable TLS certificate (%w). Either set tls.acme_domain and tls.acme_agree_tos in bridge.toml "+
				"to get a free Let's Encrypt certificate, or provide the files %s and %s (see docs/deployment.md)", err, cfg.TLSCertFile, cfg.TLSKeyFile)
		}
		tlsCfg = certs.Config()
	}
	var wire io.Writer
	if cfg.IMAPTrace {
		slog.Warn("BRIDGE_IMAP_TRACE=1: logging raw IMAP traffic, including message contents and LOGIN passwords")
		wire = os.Stderr
	}
	srv, err := imapgw.NewServer(imapgw.ServerOptions{
		DataDir: cfg.DataDir, MailflareURL: cfg.MailflareURL, PollInterval: cfg.PollInterval,
		TLS: tlsCfg, WireLog: wire, RemovalGrace: cfg.RemovalGrace,
	})
	if err != nil {
		return err
	}
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = srv.Close(shutdown)
	}()
	go func() {
		for err := range srv.Errors() {
			if connectionNoise(err) {
				slog.Info("imap connection failed", "err", err) // scanners and old clients on the public port
			} else {
				slog.Error("imap", "err", err)
			}
		}
	}()

	for _, w := range cfg.Warnings {
		slog.Warn(w)
	}
	if cfg.ConfigFile != "" {
		slog.Info("settings from config file (environment variables override it)", "file", cfg.ConfigFile)
	}
	addrs, err := servedAccounts(cfg.AccountsFile)
	if err != nil {
		return err
	}
	if len(addrs) == 0 {
		slog.Warn("no accounts to serve yet; list one under accounts in bridge.toml, or run: bridge accounts add you@example.com", "file", cfg.AccountsFile)
	}
	if err := srv.SetAccounts(ctx, addrs); err != nil {
		slog.Error("accounts", "err", err)
	}
	watched := []string{cfg.AccountsFile}
	if cfg.ConfigFile != "" {
		watched = append(watched, cfg.ConfigFile)
	}
	go accounts.WatchFiles(ctx, watched, 3*time.Second, addrs,
		func() ([]string, error) { return servedAccounts(cfg.AccountsFile) },
		func(a []string) {
			slog.Info("accounts file changed", "accounts", len(a))
			if err := srv.SetAccounts(ctx, a); err != nil {
				slog.Error("accounts", "err", err)
			}
		},
		func(err error) { slog.Error("account list not applied (keeping the previous one)", "err", err) })

	errc := make(chan error, 3)
	listen := func(addr string, implicitTLS bool) error {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		var ln net.Listener = netlimit.New(l, connPerIP, connPerWindow, slog.Default())
		if implicitTLS {
			ln = tls.NewListener(ln, tlsCfg)
		} else {
			ln = imapgw.RequireSTARTTLS(ln, tlsCfg) // no LOGIN before STARTTLS (gluon would accept it)
		}
		go func() { <-ctx.Done(); ln.Close() }()
		return srv.Serve(ctx, ln) // returns at once; gluon accepts in the background
	}
	if err := listen(cfg.IMAPAddr, true); err != nil {
		return err
	}
	if cfg.IMAPStartTLSAddr != "" {
		if err := listen(cfg.IMAPStartTLSAddr, false); err != nil {
			return err
		}
	}

	// SMTP submission: 465 implicit TLS, 587 STARTTLS (AUTH is only offered over TLS).
	sm := smtpgw.New(smtpgw.Options{
		Domain: hostname(), TLS: tlsCfg,
		Directory: func(addr string) (smtpgw.Account, bool) {
			c, ok := srv.Connector(addr)
			if !ok {
				return nil, false
			}
			return c, true
		},
	})
	var smtpListeners []net.Listener
	serveSMTP := func(addr string, implicitTLS bool) error {
		if addr == "" || addr == "off" {
			return nil
		}
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		smtpListeners = append(smtpListeners, l)
		var ln net.Listener = netlimit.New(l, connPerIP, connPerWindow, slog.Default())
		if implicitTLS {
			ln = tls.NewListener(ln, tlsCfg)
		}
		go func() {
			if err := sm.Serve(ln); err != nil && !errors.Is(err, net.ErrClosed) {
				errc <- err
			}
		}()
		return nil
	}
	if err := serveSMTP(cfg.SMTPSAddr, true); err != nil {
		return err
	}
	if err := serveSMTP(cfg.SMTPAddr, false); err != nil {
		return err
	}
	defer func() {
		// Stop taking mail, let messages being handed to Mailflare get their answer, then
		// drop the connections (docker stop gives 10 s before it kills the process).
		for _, l := range smtpListeners {
			l.Close()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := sm.Drain(ctx); err != nil {
			slog.Warn("SMTP: messages still being sent at shutdown", "err", err)
		}
		sm.Close()
	}()

	h := &health{cfg: cfg, srv: srv, client: &http.Client{Timeout: 5 * time.Second}}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", h.serve)
	if cfg.WebhookSecret != "" {
		h.hook = webhook.New(cfg.WebhookSecret, srv.PollAccounts, slog.Default())
		mux.Handle(webhook.Path, h.hook)
		slog.Info("webhook enabled: new mail triggers an immediate poll", "path", webhook.Path, "pollInterval", cfg.PollInterval)
		if cfg.WebhookHTTPSAddr != "" {
			l, err := net.Listen("tcp", cfg.WebhookHTTPSAddr)
			if err != nil {
				return err
			}
			hooks := http.NewServeMux()
			hooks.Handle(webhook.Path, h.hook) // only the hook: nothing else is exposed here
			hsrv := &http.Server{Handler: hooks, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 15 * time.Second}
			go func() {
				ln := tls.NewListener(netlimit.New(l, connPerIP, connPerWindow, slog.Default()), tlsCfg)
				if err := hsrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
					errc <- err
				}
			}()
			defer hsrv.Close()
		}
	} else if cfg.WebhookHTTPSAddr != "" {
		slog.Warn("BRIDGE_WEBHOOK_HTTPS_ADDR is set but BRIDGE_WEBHOOK_SECRET is not: the webhook stays off")
	}
	hs := &http.Server{Addr: cfg.HealthAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	defer hs.Close()

	select {
	case <-ctx.Done():
		return nil
	case err := <-errc:
		return err
	}
}

type health struct {
	hook   *webhook.Handler
	cfg    config.Config
	srv    *imapgw.Server
	client *http.Client
}

// serve reports whether Mailflare's JMAP discovery endpoint answers. An
// unauthenticated GET should redirect to /jmap/session (3xx) or return 401; both
// mean the Worker is up.
func (h *health) serve(w http.ResponseWriter, r *http.Request) {
	status, code := "ok", http.StatusOK
	upstream := "reachable"

	req, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, h.cfg.MailflareURL+"/.well-known/jmap", nil)
	client := *h.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	switch {
	case err != nil:
		status, code, upstream = "degraded", http.StatusServiceUnavailable, err.Error()
	default:
		resp.Body.Close()
		if resp.StatusCode >= 500 {
			status, code, upstream = "degraded", http.StatusServiceUnavailable, resp.Status
		}
	}

	out := map[string]any{
		"status": status, "version": version, "mailflare": upstream,
		"accounts": len(h.srv.Accounts()),
	}
	if h.hook != nil {
		out["webhook"] = h.hook.Status()
	} else {
		out["webhook"] = map[string]any{"configured": false}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(out)
}

func level(s string) slog.Level {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	}
	return slog.LevelInfo
}

func hostname() string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "localhost"
}

// connectionNoise reports whether an error from the IMAP listener is a client that
// failed to connect (TLS handshake refused, connection reset or timed out), which any
// public port sees constantly, as opposed to a fault in the bridge.
func connectionNoise(err error) bool {
	var ne net.Error
	if errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET) || (errors.As(err, &ne) && ne.Timeout()) {
		return true
	}
	msg := err.Error()
	for _, s := range []string{"tls:", "remote error: tls", "no certificate available", "connection reset by peer", "connection timed out"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}
