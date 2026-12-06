package config

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	"mailflare-imap-bridge/internal/accounts"
)

// Template is a commented example bridge.toml (`bridge config init` writes it).
//
//go:embed bridge.example.toml
var Template string

// file is bridge.toml. Unknown keys are an error, so a typo doesn't silently do nothing.
type file struct {
	MailflareURL string   `toml:"mailflare_url"`
	Accounts     []string `toml:"accounts"`
	PublicHost   string   `toml:"public_host"`
	PollInterval string   `toml:"poll_interval"`
	// RemovalGrace: how long an address must stay off accounts before its local data is deleted.
	RemovalGrace string `toml:"removal_grace"`
	LogLevel     string `toml:"log_level"`
	LogFile      string `toml:"log_file"`
	TLS          struct {
		CertFile     string `toml:"cert_file"`
		KeyFile      string `toml:"key_file"`
		ACMEDomain   string `toml:"acme_domain"`
		ACMEEmail    string `toml:"acme_email"`
		ACMEAgreeTOS bool   `toml:"acme_agree_tos"`
		ACMEStaging  bool   `toml:"acme_staging"`
		ACMECA       string `toml:"acme_ca"`
		ACMECARoot   string `toml:"acme_ca_root"`
		ACMEHTTPPort int    `toml:"acme_http_port"`
	} `toml:"tls"`
	Webhook struct {
		Secret    string `toml:"secret"`
		HTTPSAddr string `toml:"https_addr"`
	} `toml:"webhook"`
	Listen struct {
		IMAPS        string `toml:"imaps"`
		IMAPStartTLS string `toml:"imap_starttls"`
		SMTPS        string `toml:"smtps"`
		SMTP         string `toml:"smtp"`
		Health       string `toml:"health"`
	} `toml:"listen"`
	Debug struct {
		IMAPTrace bool `toml:"imap_trace"`
	} `toml:"debug"`
}

// ConfigPath is where bridge.toml is looked for: BRIDGE_CONFIG, else /config/bridge.toml
// if it exists (the compose bind mount), else bridge.toml in the data directory.
// explicit reports whether the path was named by the operator (then a missing file is an error).
func ConfigPath() (path string, explicit bool) {
	if p := os.Getenv("BRIDGE_CONFIG"); p != "" {
		return p, true
	}
	// A bind mount of a file that doesn't exist on the host shows up as a directory.
	if fi, err := os.Stat("/config/bridge.toml"); err == nil && fi.Mode().IsRegular() {
		return "/config/bridge.toml", false
	}
	dataDir, _ := Paths()
	return filepath.Join(dataDir, "bridge.toml"), false
}

// readFile parses path. A missing default file is fine (environment-only setups).
func readFile(path string, explicit bool) (f file, found bool, warnings []string, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && !explicit {
		return f, false, nil, nil
	}
	if err != nil {
		return f, false, nil, fmt.Errorf("config file: %w", err)
	}
	md, err := toml.Decode(string(data), &f)
	if err != nil {
		return f, true, nil, fmt.Errorf("%s: %w", path, err)
	}
	if un := md.Undecoded(); len(un) > 0 {
		keys := make([]string, len(un))
		for i, k := range un {
			keys[i] = k.String()
		}
		return f, true, nil, fmt.Errorf("%s: unknown setting(s): %s (see `bridge config init` for the valid ones)", path, strings.Join(keys, ", "))
	}
	if f.Webhook.Secret != "" {
		if fi, err := os.Stat(path); err == nil {
			mode := fi.Mode().Perm()
			if mode&0o022 != 0 {
				return f, true, nil, fmt.Errorf("%s holds the webhook secret but is writable by others (mode %04o): chmod 600 it", path, mode)
			}
			if mode&0o044 != 0 {
				warnings = append(warnings, fmt.Sprintf("%s holds the webhook secret and is readable by other users (mode %04o); chmod 600 it, or set BRIDGE_WEBHOOK_SECRET instead (a container bind mount needs it readable)", path, mode))
			}
		}
	}
	return f, true, warnings, nil
}

// FileAccounts reads just the accounts list from bridge.toml (for live reload). A missing
// default file means none.
func FileAccounts() ([]string, error) {
	path, explicit := ConfigPath()
	f, _, _, err := readFile(path, explicit)
	if err != nil {
		return nil, err
	}
	return normalizeAccounts(f.Accounts)
}

func normalizeAccounts(in []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, a := range in {
		n, err := accounts.Normalize(a)
		if err != nil {
			return nil, fmt.Errorf("accounts: %w", err)
		}
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}
