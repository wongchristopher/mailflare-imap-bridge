package mailflare

import (
	"errors"
	"strings"
	"testing"

	"mailflare-imap-bridge/internal/jmap"
)

func mb(id, name, parent string) jmap.Mailbox {
	m := jmap.Mailbox{ID: id, Name: name}
	if parent != "" {
		m.ParentID = &parent
	}
	return m
}

func TestResolveScope(t *testing.T) {
	one := []jmap.Mailbox{
		mb("a", "Alice Example <alice@example.com>", ""),
		mb("a~inbox", "Inbox", "a"),
		mb("a~f~1", "Archive", "a"),
	}
	two := append(append([]jmap.Mailbox{}, one...),
		mb("b", "Bob <bob@example.org>", ""),
		mb("b~inbox", "Inbox", "b"),
	)

	s, err := ResolveScope(one, " Alice@Example.com ")
	if err != nil {
		t.Fatalf("single address: %v", err)
	}
	if s.Root.ID != "a" || s.Address != "alice@example.com" {
		t.Fatalf("got %+v", s)
	}

	if _, err := ResolveScope(one, "bob@example.org"); !errors.Is(err, ErrAddressMismatch) {
		t.Fatalf("mismatch: got %v", err)
	}
	// A key reaching two addresses: the username picks one.
	if s, err := ResolveScope(two, "bob@example.org"); err != nil || s.Root.ID != "b" {
		t.Fatalf("two addresses, pick bob: %+v %v", s, err)
	}
	if s, err := ResolveScope(two, "alice@example.com"); err != nil || s.Root.ID != "a" {
		t.Fatalf("two addresses, pick alice: %+v %v", s, err)
	}
	_, err = ResolveScope(two, "carol@example.net")
	if !errors.Is(err, ErrAddressMismatch) {
		t.Fatalf("unknown address: got %v", err)
	}
	if !strings.Contains(err.Error(), "alice@example.com, bob@example.org") {
		t.Fatalf("error should list the granted addresses: %v", err)
	}
	if _, err := ResolveScope(nil, "alice@example.com"); !errors.Is(err, ErrNoAddress) {
		t.Fatalf("none: got %v", err)
	}
	// Bare-address root name.
	if s, err := ResolveScope([]jmap.Mailbox{mb("c", "carol@example.net", "")}, "carol@example.net"); err != nil || s.Address != "carol@example.net" {
		t.Fatalf("bare address: %+v %v", s, err)
	}
}

func TestCheckAccounts(t *testing.T) {
	if err := CheckAccounts(&jmap.Session{Accounts: map[string]jmap.Account{"u1": {}}}); err != nil {
		t.Fatal(err)
	}
	if err := CheckAccounts(&jmap.Session{Accounts: map[string]jmap.Account{"u1": {}, "u2": {}}}); !errors.Is(err, ErrMultipleAccounts) {
		t.Fatalf("got %v", err)
	}
}
