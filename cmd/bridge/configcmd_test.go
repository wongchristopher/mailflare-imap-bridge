package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestAccountsFromBothFiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BRIDGE_DATA_DIR", dir)
	t.Setenv("BRIDGE_ACCOUNTS_FILE", filepath.Join(dir, "accounts.txt"))
	t.Setenv("BRIDGE_CONFIG", filepath.Join(dir, "bridge.toml"))
	t.Setenv("MAILFLARE_URL", "")
	os.WriteFile(filepath.Join(dir, "bridge.toml"), []byte("mailflare_url = \"https://m.example.com\"\naccounts = [\"b@example.com\", \"shared@example.com\"]\n"), 0o600)
	run := func(args ...string) (int, string) {
		var out bytes.Buffer
		code := accountsCmd(args, &out, &out)
		return code, out.String()
	}

	if code, out := run("add", "a@example.com", "shared@example.com", "b@example.com"); code != 0 ||
		!strings.Contains(out, "a@example.com: added") || strings.Count(out, "already listed in bridge.toml") != 2 {
		t.Fatalf("add: %d %q", code, out)
	}
	got, err := servedAccounts(filepath.Join(dir, "accounts.txt"))
	if err != nil || !slices.Equal(got, []string{"a@example.com", "b@example.com", "shared@example.com"}) {
		t.Fatalf("served %v %v", got, err)
	}
	if _, out := run("list"); !strings.Contains(out, "bridge.toml") || !strings.Contains(out, "accounts file") {
		t.Fatalf("list should say where each comes from: %q", out)
	}
	// Removing something that only the config file lists is refused with an explanation.
	if code, out := run("remove", "b@example.com"); code != 1 || !strings.Contains(out, "listed in bridge.toml") {
		t.Fatalf("remove config-listed: %d %q", code, out)
	}
	if code, out := run("remove", "a@example.com"); code != 0 || !strings.Contains(out, "removed") {
		t.Fatalf("remove file-listed: %d %q", code, out)
	}
	// A broken config file stops the commands rather than serving a partial list.
	os.WriteFile(filepath.Join(dir, "bridge.toml"), []byte("mailflare_url = = x"), 0o600)
	if code, _ := run("list"); code != 1 {
		t.Fatalf("broken config: %d", code)
	}
}

func TestConfigInitAndShow(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "bridge.toml")
	t.Setenv("BRIDGE_DATA_DIR", dir)
	t.Setenv("BRIDGE_ACCOUNTS_FILE", filepath.Join(dir, "accounts.txt"))
	t.Setenv("BRIDGE_CONFIG", path)
	t.Setenv("MAILFLARE_URL", "")
	t.Setenv("BRIDGE_IMAP_ADDR", "")
	run := func(args ...string) (int, string) {
		var out bytes.Buffer
		code := configCmd(args, &out, &out)
		return code, out.String()
	}
	if code, out := run("init"); code != 0 || !strings.Contains(out, "wrote") {
		t.Fatalf("init: %d %q", code, out)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file mode: %v %v", fi, err)
	}
	if code, out := run("init"); code != 1 || !strings.Contains(out, "not overwriting") {
		t.Fatalf("second init: %d %q", code, out)
	}
	// The untouched template needs a real URL before it works... and it does have one to edit.
	t.Setenv("BRIDGE_WEBHOOK_SECRET", "whsec_topsecret")
	t.Setenv("BRIDGE_POLL_INTERVAL", "30s")
	code, out := run("show")
	if code != 0 || strings.Contains(out, "whsec_topsecret") || !strings.Contains(out, "webhook.secret         (set)") ||
		!strings.Contains(out, "[env BRIDGE_POLL_INTERVAL]") || !strings.Contains(out, "[file]") || !strings.Contains(out, "[default]") {
		t.Fatalf("show: %d\n%s", code, out)
	}
}
