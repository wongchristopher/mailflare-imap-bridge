// Package accounts holds the list of addresses the bridge serves (the accounts file)
// and the registry that maps each one to its gluon user ID.
//
// The accounts file is plain text, one address per line, '#' starts a comment:
//
//	# family
//	alex@example.com
//	kid@example.com   # IMAP only
//
// It holds no passwords: each mail app logs in with a Mailflare app password, which
// the bridge checks with Mailflare and keeps only in memory.
package accounts

import (
	"bytes"
	"errors"
	"fmt"
	"net/mail"
	"os"
	"strings"

	"mailflare-imap-bridge/internal/fsutil"
)

// Normalize returns the canonical (lower-cased, trimmed) form of a bare address, or
// an error if s is not a single bare address.
func Normalize(s string) (string, error) {
	s = strings.TrimSpace(s)
	a, err := mail.ParseAddress(s)
	if err != nil || a.Name != "" || a.Address != s && "<"+a.Address+">" != s {
		return "", fmt.Errorf("not a bare email address: %q", s)
	}
	return strings.ToLower(a.Address), nil
}

// Parse reads an accounts file. Addresses are normalized and de-duplicated, in file
// order. Any invalid line fails the whole file, so a typo can't silently drop an
// account.
func Parse(data []byte) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	var errs []error
	for i, line := range strings.Split(string(data), "\n") {
		line = stripComment(line)
		if line == "" {
			continue
		}
		addr, err := Normalize(line)
		if err != nil {
			errs = append(errs, fmt.Errorf("line %d: %w", i+1, err))
			continue
		}
		if !seen[addr] {
			seen[addr] = true
			out = append(out, addr)
		}
	}
	return out, errors.Join(errs...)
}

func stripComment(line string) string {
	if i := strings.IndexByte(line, '#'); i >= 0 {
		line = line[:i]
	}
	return strings.TrimSpace(line)
}

// Load reads and parses the accounts file. A missing file is an empty list.
func Load(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	addrs, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return addrs, nil
}

// Add appends addr to the file unless it is already listed. It reports whether the
// file changed. Comments and other lines are kept as they are.
func Add(path, addr string) (bool, error) {
	addr, err := Normalize(addr)
	if err != nil {
		return false, err
	}
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	existing, err := Parse(data)
	if err != nil {
		return false, fmt.Errorf("%s: fix the file first: %w", path, err)
	}
	for _, a := range existing {
		if a == addr {
			return false, nil
		}
	}
	if len(data) > 0 && !bytes.HasSuffix(data, []byte("\n")) {
		data = append(data, '\n')
	}
	data = append(data, addr+"\n"...)
	return true, fsutil.WriteAtomic(path, data, 0o644)
}

// Remove deletes every line listing addr (with its trailing comment). It reports
// whether the file changed.
func Remove(path, addr string) (bool, error) {
	addr, err := Normalize(addr)
	if err != nil {
		return false, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	lines := strings.SplitAfter(string(data), "\n")
	kept := lines[:0]
	changed := false
	for _, line := range lines {
		if a, err := Normalize(stripComment(line)); err == nil && a == addr {
			changed = true
			continue
		}
		kept = append(kept, line)
	}
	if !changed {
		return false, nil
	}
	return true, fsutil.WriteAtomic(path, []byte(strings.Join(kept, "")), 0o644)
}
