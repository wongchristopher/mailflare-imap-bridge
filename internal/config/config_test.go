package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestFromEnvDefaults(t *testing.T) {
	t.Setenv("MAILFLARE_URL", "https://mail.example.com/")
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if c.MailflareURL != "https://mail.example.com" {
		t.Errorf("trailing slash not trimmed: %q", c.MailflareURL)
	}
	if c.IMAPAddr != ":1993" || c.DataDir != "/data" {
		t.Errorf("unexpected defaults: %+v", c)
	}
}

func TestFromEnvRejectsBadInput(t *testing.T) {
	cases := map[string]map[string]string{
		"missing url": {"MAILFLARE_URL": ""},
		"http url":    {"MAILFLARE_URL": "http://mail.example.com"},
		"fast poll":   {"MAILFLARE_URL": "https://mail.example.com", "BRIDGE_POLL_INTERVAL": "1s"},
	}
	for name, vars := range cases {
		t.Run(name, func(t *testing.T) {
			for k, v := range vars {
				t.Setenv(k, v)
			}
			if _, err := FromEnv(); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func writeCfg(t *testing.T, mode os.FileMode, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "bridge.toml")
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BRIDGE_CONFIG", p)
	t.Setenv("MAILFLARE_URL", "")
	return p
}

func TestFileSettingsAndPrecedence(t *testing.T) {
	writeCfg(t, 0o600, `
mailflare_url = "https://mail.example.com/"
accounts = ["Alex@Example.com", "pat@example.com", "alex@example.com"]
poll_interval = "45s"
[tls]
acme_domain = "mail.example.org"
acme_agree_tos = true
acme_http_port = 8080
[webhook]
secret = "whsec_file"
[listen]
imaps = ":2993"
imap_starttls = "off"
`)
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if c.MailflareURL != "https://mail.example.com" || c.PollInterval.String() != "45s" || c.IMAPAddr != ":2993" || c.IMAPStartTLSAddr != "" ||
		c.ACMEDomain != "mail.example.org" || !c.ACMEAgreeTOS || c.ACMEHTTPPort != 8080 || c.WebhookSecret != "whsec_file" || c.PublicHost != "mail.example.org" {
		t.Fatalf("file settings: %+v", c)
	}
	if !slices.Equal(c.FileAccounts, []string{"alex@example.com", "pat@example.com"}) {
		t.Fatalf("accounts %v", c.FileAccounts)
	}
	if c.Sources["listen.imaps"] != "file" || c.Sources["listen.smtp"] != "default" {
		t.Fatalf("sources %v", c.Sources)
	}

	// The environment beats the file; the file beats defaults.
	t.Setenv("BRIDGE_IMAP_ADDR", ":3993")
	t.Setenv("BRIDGE_WEBHOOK_SECRET", "whsec_env")
	t.Setenv("MAILFLARE_URL", "https://other.example.com")
	c, err = FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if c.IMAPAddr != ":3993" || c.WebhookSecret != "whsec_env" || c.MailflareURL != "https://other.example.com" || c.PollInterval.String() != "45s" {
		t.Fatalf("env override: %+v", c)
	}
	if c.Sources["listen.imaps"] != "env BRIDGE_IMAP_ADDR" {
		t.Fatalf("sources %v", c.Sources)
	}
}

func TestFileProblems(t *testing.T) {
	// A typo is an error, not a silent no-op.
	writeCfg(t, 0o600, "mailflare_url = \"https://m.example.com\"\npol_interval = \"30s\"\n")
	if _, err := FromEnv(); err == nil || !strings.Contains(err.Error(), "pol_interval") {
		t.Fatalf("unknown key: %v", err)
	}
	// Bad address, bad TOML, missing explicit file.
	writeCfg(t, 0o600, "mailflare_url = \"https://m.example.com\"\naccounts = [\"not an address\"]\n")
	if _, err := FromEnv(); err == nil {
		t.Fatal("bad address accepted")
	}
	writeCfg(t, 0o600, "mailflare_url = = oops")
	if _, err := FromEnv(); err == nil {
		t.Fatal("bad TOML accepted")
	}
	t.Setenv("BRIDGE_CONFIG", filepath.Join(t.TempDir(), "nope.toml"))
	if _, err := FromEnv(); err == nil {
		t.Fatal("missing explicit config accepted")
	}
}

func TestSecretFilePermissions(t *testing.T) {
	body := "mailflare_url = \"https://m.example.com\"\n[webhook]\nsecret = \"whsec_x\"\n"
	writeCfg(t, 0o622, body)
	if _, err := FromEnv(); err == nil || !strings.Contains(err.Error(), "writable") {
		t.Fatalf("group/other-writable file with a secret: %v", err)
	}
	writeCfg(t, 0o644, body)
	c, err := FromEnv()
	if err != nil || len(c.Warnings) != 1 {
		t.Fatalf("readable file with a secret should warn: %v %v", err, c.Warnings)
	}
	writeCfg(t, 0o600, body)
	if c, err := FromEnv(); err != nil || len(c.Warnings) != 0 {
		t.Fatalf("private file: %v %v", err, c.Warnings)
	}
	// No secret in the file: permissions don't matter.
	writeCfg(t, 0o644, "mailflare_url = \"https://m.example.com\"\n")
	if c, err := FromEnv(); err != nil || len(c.Warnings) != 0 {
		t.Fatalf("no secret: %v %v", err, c.Warnings)
	}
}

func TestTemplateParses(t *testing.T) {
	p := writeCfg(t, 0o600, Template)
	c, err := FromEnv()
	if err != nil || c.ConfigFile != p || len(c.FileAccounts) != 0 {
		t.Fatalf("template: %v %+v", err, c)
	}
}

// The copy at the repository root (what people cp) must match the one `bridge config init` writes.
func TestRootExampleMatchesTemplate(t *testing.T) {
	b, err := os.ReadFile("../../bridge.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != Template {
		t.Fatal("bridge.example.toml differs from internal/config/bridge.example.toml: copy one over the other")
	}
}
