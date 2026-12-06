package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"mailflare-imap-bridge/internal/config"
)

const configUsage = `usage: bridge config show     print the settings in effect and where each came from
       bridge config init [path]   write a commented example bridge.toml (mode 0600)

Settings come from bridge.toml, overridden by BRIDGE_... environment variables. The file is
BRIDGE_CONFIG, else /config/bridge.toml if present, else bridge.toml in the data directory.`

// configCmd runs "bridge config ..." and returns the exit code.
func configCmd(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, configUsage)
		return 2
	}
	switch args[0] {
	case "init":
		path, _ := config.ConfigPath()
		if len(args) > 1 {
			path = args[1]
		}
		if _, err := os.Stat(path); err == nil {
			fmt.Fprintf(stderr, "%s already exists; not overwriting it\n", path)
			return 1
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		if err := os.WriteFile(path, []byte(config.Template), 0o600); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintf(stdout, "wrote %s: set mailflare_url and accounts, then start (or restart) the bridge\n", path)
		return 0
	case "show":
		c, err := config.FromEnv()
		if err != nil {
			fmt.Fprintln(stderr, "config:", err)
			return 1
		}
		file := c.ConfigFile
		if file == "" {
			file = "(none; using environment and defaults)"
		}
		fmt.Fprintf(stdout, "config file: %s\n", file)
		for _, w := range c.Warnings {
			fmt.Fprintf(stdout, "warning: %s\n", w)
		}
		secret := ""
		if c.WebhookSecret != "" {
			secret = "(set)"
		}
		rows := map[string]string{
			"mailflare_url": c.MailflareURL, "public_host": c.PublicHost, "poll_interval": c.PollInterval.String(), "log_level": c.LogLevel, "log_file": c.LogFile, "removal_grace": c.RemovalGrace.String(),
			"listen.imaps": c.IMAPAddr, "listen.imap_starttls": c.IMAPStartTLSAddr, "listen.smtps": c.SMTPSAddr, "listen.smtp": c.SMTPAddr, "listen.health": c.HealthAddr,
			"tls.cert_file": c.TLSCertFile, "tls.key_file": c.TLSKeyFile, "tls.acme_domain": c.ACMEDomain, "tls.acme_email": c.ACMEEmail,
			"tls.acme_agree_tos": fmt.Sprint(c.ACMEAgreeTOS), "tls.acme_staging": fmt.Sprint(c.ACMEStaging), "tls.acme_ca": c.ACMECA, "tls.acme_ca_root": c.ACMECARoot,
			"tls.acme_http_port": fmt.Sprint(c.ACMEHTTPPort), "webhook.secret": secret, "webhook.https_addr": c.WebhookHTTPSAddr, "debug.imap_trace": fmt.Sprint(c.IMAPTrace),
		}
		keys := make([]string, 0, len(rows))
		for k := range rows {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(stdout, "  %-22s %-44s [%s]\n", k, rows[k], c.Sources[k])
		}
		served, err := servedAccounts(c.AccountsFile)
		if err != nil {
			fmt.Fprintln(stderr, "accounts:", err)
			return 1
		}
		fmt.Fprintf(stdout, "  accounts               %d served (bridge.toml: %d, accounts file %s)\n", len(served), len(c.FileAccounts), c.AccountsFile)
		return 0
	}
	fmt.Fprintln(stderr, configUsage)
	return 2
}
