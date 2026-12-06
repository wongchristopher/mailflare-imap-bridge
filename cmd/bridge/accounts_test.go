package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestAccountsCmd(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BRIDGE_DATA_DIR", dir)
	t.Setenv("BRIDGE_ACCOUNTS_FILE", filepath.Join(dir, "accounts.txt"))
	run := func(args ...string) (int, string) {
		var out bytes.Buffer
		code := accountsCmd(args, &out, &out)
		return code, out.String()
	}
	if code, out := run("add", "A@Example.com", "bad"); code != 1 || !strings.Contains(out, "A@Example.com: added") || !strings.Contains(out, "bad: not a bare email address") {
		t.Fatalf("add: %d %q", code, out)
	}
	if code, out := run("list"); code != 0 || !strings.Contains(out, "a@example.com") || !strings.Contains(out, "not loaded yet") {
		t.Fatalf("list: %d %q", code, out)
	}
	if code, out := run("remove", "a@example.com"); code != 0 || !strings.Contains(out, "removed") {
		t.Fatalf("remove: %d %q", code, out)
	}
	if code, out := run("list"); code != 0 || !strings.Contains(out, "no accounts") {
		t.Fatalf("list after remove: %d %q", code, out)
	}
	if code, _ := run("frobnicate"); code != 2 {
		t.Fatalf("unknown subcommand: %d", code)
	}
}
