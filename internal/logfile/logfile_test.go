package logfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRolloverAndMode(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bridge.log")
	w, err := Open(p, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	line := strings.Repeat("x", 39) + "\n" // 40 bytes
	for range 7 {
		if n, err := w.Write([]byte(line)); err != nil || n != 40 {
			t.Fatalf("write: %d %v", n, err)
		}
	}
	cur, _ := os.ReadFile(p)
	old, err := os.ReadFile(p + ".1")
	if err != nil {
		t.Fatal("no rolled file:", err)
	}
	if len(cur) > 100 || len(old) > 100 || len(old) == 0 || len(cur) == 0 {
		t.Fatalf("current %d, previous %d", len(cur), len(old))
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v", fi.Mode())
	}
}

func TestAppendsAcrossOpens(t *testing.T) {
	p := filepath.Join(t.TempDir(), "b.log")
	for _, s := range []string{"one\n", "two\n"} {
		w, err := Open(p, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(s))
		w.Close()
	}
	if b, _ := os.ReadFile(p); string(b) != "one\ntwo\n" {
		t.Fatalf("%q", b)
	}
}

func TestUnwritableDoesNotBreakCaller(t *testing.T) {
	if _, err := Open("/nonexistent-dir/x.log", 10); err == nil {
		t.Fatal("opening an unwritable path should report an error")
	}
}
