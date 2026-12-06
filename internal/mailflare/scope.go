// Package mailflare holds Mailflare-specific rules layered on the generic JMAP client.
package mailflare

import (
	"errors"
	"fmt"
	"net/mail"
	"sort"
	"strings"

	"mailflare-imap-bridge/internal/jmap"
)

// Login scoping errors. Each one refuses the IMAP/SMTP login. An app password may
// reach several Mailflare addresses; each IMAP login sees exactly one of them, chosen
// by the username.
var (
	ErrNoAddress        = errors.New("mailflare: app password grants no mailbox")
	ErrMultipleAccounts = errors.New("mailflare: app password grants more than one JMAP account")
	ErrAddressMismatch  = errors.New("mailflare: app password does not grant the mailbox for this username")
)

// Scope is the single address one IMAP login works in.
type Scope struct {
	Root    jmap.Mailbox // the top-level mailbox for the address; system folders and user folders are its children
	Address string       // lower-cased email address parsed from Root.Name
}

// ResolveScope picks, from the mailboxes an app password can see, the one Mailflare
// address the client logged in as. Mailflare models each address as a top-level mailbox
// named "Display Name <addr>". Other addresses the key reaches are ignored:
// they are separate IMAP accounts, each logged in under its own address.
func ResolveScope(mailboxes []jmap.Mailbox, username string) (Scope, error) {
	want := strings.ToLower(strings.TrimSpace(username))
	var granted []string
	for _, m := range mailboxes {
		if m.ParentID != nil && *m.ParentID != "" {
			continue
		}
		addr := addressOf(m.Name)
		if addr == want {
			return Scope{Root: m, Address: addr}, nil
		}
		granted = append(granted, addr)
	}
	if len(granted) == 0 {
		return Scope{}, ErrNoAddress
	}
	sort.Strings(granted)
	return Scope{}, fmt.Errorf("%w (username %q; key grants: %s)", ErrAddressMismatch, username, strings.Join(granted, ", "))
}

// CheckAccounts refuses a session exposing more than one JMAP account.
func CheckAccounts(s *jmap.Session) error {
	switch len(s.Accounts) {
	case 0:
		return ErrNoAddress
	case 1:
		return nil
	default:
		return fmt.Errorf("%w (%d)", ErrMultipleAccounts, len(s.Accounts))
	}
}

// addressOf extracts the email address from a mailbox name like "Alex <c@example.com>".
// A bare address is returned as is. Always lower-cased.
func addressOf(name string) string {
	if a, err := mail.ParseAddress(name); err == nil {
		return strings.ToLower(a.Address)
	}
	return strings.ToLower(strings.TrimSpace(name))
}
