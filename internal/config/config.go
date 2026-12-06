// Package config loads the bridge's settings from bridge.toml and environment variables
// (the environment wins). Every setting has a default that works inside the container
// built by the Dockerfile, so the only required setting is mailflare_url / MAILFLARE_URL.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	// ConfigFile is the bridge.toml that was read ("" if there is none).
	ConfigFile string
	// FileAccounts are the addresses listed in bridge.toml (the accounts file adds more).
	FileAccounts []string
	// Sources says where each setting came from (key -> "env NAME" | "file" | "default").
	Sources map[string]string
	// Warnings are problems worth logging that don't stop the bridge.
	Warnings []string

	// MailflareURL is the base URL of the Mailflare install, without a trailing slash.
	// The JMAP session is discovered at MailflareURL + "/.well-known/jmap".
	MailflareURL string

	// DataDir holds gluon's SQLite state (UIDs, local-only flags), the message cache,
	// the account registry and the store key.
	DataDir string

	// AccountsFile lists the addresses the bridge serves, one per line.
	// Re-read when it changes. Default: DataDir/accounts.txt.
	AccountsFile string

	// Listen addresses inside the container. The host maps 993/465/587 onto these, so the
	// process never needs root or CAP_NET_BIND_SERVICE.
	IMAPAddr         string // implicit TLS IMAP (host 993)
	IMAPStartTLSAddr string // IMAP with STARTTLS required (host 143); "" or "off" disables
	SMTPSAddr        string // implicit TLS submission (host 465)
	SMTPAddr         string // STARTTLS submission (host 587)

	// HealthAddr serves /healthz. Publish it on 127.0.0.1 only.
	HealthAddr string

	// TLS certificate and key (PEM), used when no ACME domain is set.
	TLSCertFile string
	TLSKeyFile  string

	// ACME: get the certificate from Let's Encrypt (HTTP-01) instead of the files above.
	// Set ACMEDomain to turn it on.
	ACMEDomain   string
	ACMEEmail    string // optional, for expiry warnings
	ACMEAgreeTOS bool   // must be set: accepts the CA's terms of service
	ACMEStaging  bool   // Let's Encrypt staging CA (untrusted certificates)
	ACMECA       string // other CA directory URL (tests)
	ACMECARoot   string // PEM root to trust for that CA
	ACMEHTTPPort int    // HTTP-01 listener inside the container (host 80 maps here)

	// Webhook: Mailflare's message.inbound webhook triggers an immediate poll. Set the secret
	// Mailflare showed when the webhook was created to turn it on.
	WebhookSecret string
	// WebhookHTTPSAddr serves the webhook over HTTPS with the bridge's own certificate, for
	// setups without a reverse proxy ("" = off; the hook is always on the health listener too).
	WebhookHTTPSAddr string
	// PublicHost is the name mail apps and Mailflare reach this bridge by (only used to print instructions).
	PublicHost string

	// PollInterval is how often each account's sync engine asks Mailflare for changes.
	PollInterval time.Duration

	LogLevel string
	LogFile  string // also write the log here (rolled at 5 MB), readable without the container runtime

	// RemovalGrace is how long an address must be off the accounts list before the bridge
	// deletes its local data (never Mailflare's mail). A slip in the config is then recoverable.
	RemovalGrace time.Duration

	// IMAPTrace logs raw IMAP traffic (message contents included). Debugging only.
	IMAPTrace bool
}

// FromEnv loads the settings: environment variables (BRIDGE_...) beat bridge.toml,
// which beats the defaults. The name is historical; it reads the file too.
func FromEnv() (Config, error) {
	path, explicit := ConfigPath()
	f, found, warnings, err := readFile(path, explicit)
	if err != nil {
		return Config{}, err
	}
	r := &resolver{src: map[string]string{}}
	c := Config{Warnings: warnings, Sources: r.src}
	if found {
		c.ConfigFile = path
	}

	c.DataDir, c.AccountsFile = Paths()
	if c.FileAccounts, err = normalizeAccounts(f.Accounts); err != nil {
		return c, err
	}
	c.MailflareURL = strings.TrimRight(r.str("mailflare_url", "MAILFLARE_URL", f.MailflareURL, ""), "/")
	c.IMAPAddr = r.str("listen.imaps", "BRIDGE_IMAP_ADDR", f.Listen.IMAPS, ":1993")
	c.IMAPStartTLSAddr = r.str("listen.imap_starttls", "BRIDGE_IMAP_STARTTLS_ADDR", f.Listen.IMAPStartTLS, ":1143")
	c.SMTPSAddr = r.str("listen.smtps", "BRIDGE_SMTPS_ADDR", f.Listen.SMTPS, ":1465")
	c.SMTPAddr = r.str("listen.smtp", "BRIDGE_SMTP_ADDR", f.Listen.SMTP, ":1587")
	c.HealthAddr = r.str("listen.health", "BRIDGE_HEALTH_ADDR", f.Listen.Health, ":8080")
	c.TLSCertFile = r.str("tls.cert_file", "BRIDGE_TLS_CERT", f.TLS.CertFile, "/tls/fullchain.pem")
	c.TLSKeyFile = r.str("tls.key_file", "BRIDGE_TLS_KEY", f.TLS.KeyFile, "/tls/privkey.pem")
	c.LogLevel = r.str("log_level", "BRIDGE_LOG_LEVEL", f.LogLevel, "info")
	c.LogFile = r.str("log_file", "BRIDGE_LOG_FILE", f.LogFile, "")
	if c.IMAPStartTLSAddr == "off" {
		c.IMAPStartTLSAddr = ""
	}
	c.IMAPTrace = r.boolean("debug.imap_trace", "BRIDGE_IMAP_TRACE", f.Debug.IMAPTrace)
	c.WebhookSecret = strings.TrimSpace(r.secret("webhook.secret", "BRIDGE_WEBHOOK_SECRET", f.Webhook.Secret))
	c.WebhookHTTPSAddr = r.str("webhook.https_addr", "BRIDGE_WEBHOOK_HTTPS_ADDR", f.Webhook.HTTPSAddr, "")
	c.ACMEDomain = r.str("tls.acme_domain", "BRIDGE_ACME_DOMAIN", f.TLS.ACMEDomain, "")
	c.PublicHost = r.str("public_host", "BRIDGE_PUBLIC_HOST", f.PublicHost, c.ACMEDomain)
	c.ACMEEmail = r.str("tls.acme_email", "BRIDGE_ACME_EMAIL", f.TLS.ACMEEmail, "")
	c.ACMEAgreeTOS = r.boolean("tls.acme_agree_tos", "BRIDGE_ACME_AGREE_TOS", f.TLS.ACMEAgreeTOS)
	c.ACMEStaging = r.boolean("tls.acme_staging", "BRIDGE_ACME_STAGING", f.TLS.ACMEStaging)
	c.ACMECA = r.str("tls.acme_ca", "BRIDGE_ACME_CA", f.TLS.ACMECA, "")
	c.ACMECARoot = r.str("tls.acme_ca_root", "BRIDGE_ACME_CA_ROOT", f.TLS.ACMECARoot, "")
	portDef := "1080"
	if f.TLS.ACMEHTTPPort != 0 {
		portDef = strconv.Itoa(f.TLS.ACMEHTTPPort)
	}
	portStr := r.str("tls.acme_http_port", "BRIDGE_ACME_HTTP_PORT", portDef, "1080")
	if c.ACMEHTTPPort, err = strconv.Atoi(portStr); err != nil || c.ACMEHTTPPort < 1 || c.ACMEHTTPPort > 65535 {
		return c, fmt.Errorf("tls.acme_http_port / BRIDGE_ACME_HTTP_PORT: %q is not a port", portStr)
	}

	graceStr := r.str("removal_grace", "BRIDGE_REMOVAL_GRACE", f.RemovalGrace, "2m")
	if c.RemovalGrace, err = time.ParseDuration(graceStr); err != nil || c.RemovalGrace < 0 {
		return c, fmt.Errorf("removal_grace / BRIDGE_REMOVAL_GRACE: %q is not a duration like 2m (0 deletes at once)", graceStr)
	}

	// With the webhook doing the fast path, polling only has to catch changes made in
	// Mailflare's web UI (moves, flags, deletes), which the hook doesn't report.
	defPoll := "20s"
	if c.WebhookSecret != "" {
		defPoll = "60s"
	}
	poll, err := time.ParseDuration(r.str("poll_interval", "BRIDGE_POLL_INTERVAL", f.PollInterval, defPoll))
	if err != nil {
		return c, fmt.Errorf("poll_interval / BRIDGE_POLL_INTERVAL: %w", err)
	}
	if poll < 5*time.Second {
		// Mailflare's EventSource pings no faster than every 10 s; polling harder only burns Worker CPU.
		return c, errors.New("poll_interval / BRIDGE_POLL_INTERVAL must be at least 5s")
	}
	c.PollInterval = poll

	if c.MailflareURL == "" {
		return c, errors.New("mailflare_url (or MAILFLARE_URL) is required, e.g. https://mail.example.com")
	}
	u, err := url.Parse(c.MailflareURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return c, fmt.Errorf("mailflare_url must be an https URL, got %q", c.MailflareURL)
	}
	return c, nil
}

// resolver picks each setting from the environment, then the file, then a default,
// and remembers which one it used (for `bridge config show`).
type resolver struct{ src map[string]string }

func (r *resolver) str(key, envName, fileVal, def string) string {
	if v, ok := os.LookupEnv(envName); ok && v != "" {
		r.src[key] = "env " + envName
		return v
	}
	if fileVal != "" {
		r.src[key] = "file"
		return fileVal
	}
	r.src[key] = "default"
	return def
}

func (r *resolver) secret(key, envName, fileVal string) string {
	return r.str(key, envName, fileVal, "")
}

func (r *resolver) boolean(key, envName string, fileVal bool) bool {
	if v, ok := os.LookupEnv(envName); ok && v != "" {
		r.src[key] = "env " + envName
		return v == "1" || strings.EqualFold(v, "true")
	}
	if fileVal {
		r.src[key] = "file"
		return true
	}
	r.src[key] = "default"
	return false
}

// Paths returns the data directory and accounts file from the environment. Unlike
// FromEnv it needs no other settings, for the "bridge accounts" subcommands.
func Paths() (dataDir, accountsFile string) {
	dataDir = env("BRIDGE_DATA_DIR", "/data")
	return dataDir, env("BRIDGE_ACCOUNTS_FILE", filepath.Join(dataDir, "accounts.txt"))
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}
