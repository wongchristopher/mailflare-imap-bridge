package accounts

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	got, err := Parse([]byte("# family\nAlex@Example.com\n\n  kid@example.com   # IMAP only\nalex@example.com\n<x@y.org>\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"alex@example.com", "kid@example.com", "x@y.org"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestParseRejects(t *testing.T) {
	for _, bad := range []string{"not-an-address", "Alex <c@example.com>", "a@b.com, c@d.com"} {
		_, err := Parse([]byte("ok@example.com\n" + bad + "\n"))
		if err == nil || !strings.Contains(err.Error(), "line 2") {
			t.Errorf("%q: got %v, want a line 2 error", bad, err)
		}
	}
}

func TestLoadMissing(t *testing.T) {
	got, err := Load(filepath.Join(t.TempDir(), "nope.txt"))
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestAddRemove(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.txt")
	os.WriteFile(path, []byte("# keep me\na@example.com # first"), 0o644)

	if changed, err := Add(path, "B@Example.com"); err != nil || !changed {
		t.Fatalf("add: %v %v", changed, err)
	}
	if changed, err := Add(path, "b@example.com"); err != nil || changed {
		t.Fatalf("re-add: %v %v", changed, err)
	}
	if _, err := Add(path, "Name <c@example.com>"); err == nil {
		t.Fatal("add accepted a display name")
	}
	data, _ := os.ReadFile(path)
	if string(data) != "# keep me\na@example.com # first\nb@example.com\n" {
		t.Fatalf("after add: %q", data)
	}

	if changed, err := Remove(path, "A@example.com"); err != nil || !changed {
		t.Fatalf("remove: %v %v", changed, err)
	}
	if changed, err := Remove(path, "zzz@example.com"); err != nil || changed {
		t.Fatalf("remove missing: %v %v", changed, err)
	}
	data, _ = os.ReadFile(path)
	if string(data) != "# keep me\nb@example.com\n" {
		t.Fatalf("after remove: %q", data)
	}
}

func TestAddRefusesBrokenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.txt")
	os.WriteFile(path, []byte("garbage line\n"), 0o644)
	if _, err := Add(path, "a@example.com"); err == nil {
		t.Fatal("Add wrote to a file that doesn't parse")
	}
}

func TestRegistry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.json")
	r, err := OpenRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	r.Set("b@example.com", "id-b")
	r.Set("a@example.com", "id-a")
	r.Delete("b@example.com")

	r2, err := OpenRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	if id, ok := r2.UserID("a@example.com"); !ok || id != "id-a" {
		t.Fatalf("reopen: %q %v", id, ok)
	}
	if got := r2.Addresses(); !slices.Equal(got, []string{"a@example.com"}) {
		t.Fatalf("addresses %v", got)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("registry mode %v", fi.Mode())
	}
}

func TestWatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.txt")
	os.WriteFile(path, []byte("a@example.com\n"), 0o644)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	changes := make(chan []string, 4)
	errs := make(chan error, 4)
	go Watch(ctx, path, 10*time.Millisecond, []string{"a@example.com"},
		func(a []string) { changes <- a }, func(err error) { errs <- err })

	time.Sleep(30 * time.Millisecond)
	replaceFile(path, "a@example.com\nbroken\n")
	select {
	case <-errs:
	case <-time.After(2 * time.Second):
		t.Fatal("no error for a broken file")
	}
	replaceFile(path, "a@example.com\nb@example.com\n")
	select {
	case got := <-changes:
		if !slices.Equal(got, []string{"a@example.com", "b@example.com"}) {
			t.Fatalf("got %v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no change seen")
	}
}

func TestWatchFilesNoticesAnyFile(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.txt"), filepath.Join(dir, "b.toml")
	os.WriteFile(a, []byte("x@example.com\n"), 0o600)
	os.WriteFile(b, []byte("y"), 0o600)
	load := func() ([]string, error) {
		bb, _ := os.ReadFile(b)
		aa, err := Load(a)
		return append(aa, string(bb)+"@example.com"), err
	}
	cur, _ := load()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	changes := make(chan []string, 4)
	go WatchFiles(ctx, []string{a, b}, 10*time.Millisecond, cur, load, func(l []string) { changes <- l }, func(error) {})
	time.Sleep(50 * time.Millisecond)
	replaceFile(b, "zz") // only the second file changes
	select {
	case l := <-changes:
		if !slices.Equal(l, []string{"x@example.com", "zz@example.com"}) {
			t.Fatalf("got %v", l)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("change in the second file not noticed")
	}
}

// replaceFile swaps a file's contents in one step (temp file, then rename), as the bridge
// does itself. os.WriteFile truncates first, and a watcher polling every few
// milliseconds can read the file empty in between.
func replaceFile(path, content string) {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		panic(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		panic(err)
	}
}
