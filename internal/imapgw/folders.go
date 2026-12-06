// Package imapgw connects gluon (the IMAP server engine) to Mailflare: a gluon
// connector per address, its sync engine, and the folder naming rules.
package imapgw

import (
	"strings"

	"mailflare-imap-bridge/internal/jmap"
)

// Delimiter is the IMAP hierarchy separator the bridge uses.
const Delimiter = "/"

// Folder is a Mailflare mailbox as IMAP shows it.
type Folder struct {
	ID   string   // JMAP mailbox id
	Name []string // IMAP name, one element per hierarchy level
	Attr string   // SPECIAL-USE attribute (\Sent, ...) or "" (also for INBOX)
	Role string   // JMAP role, "" for user folders
}

// systemNames are the IMAP names of Mailflare's role folders. Mailflare calls the junk
// role "Spam"; IMAP clients expect Junk.
var systemNames = map[string]struct{ name, attr string }{
	"inbox":   {"INBOX", ""},
	"drafts":  {"Drafts", `\Drafts`},
	"sent":    {"Sent", `\Sent`},
	"archive": {"Archive", `\Archive`},
	"junk":    {"Junk", `\Junk`},
	"trash":   {"Trash", `\Trash`},
}

// IsReserved reports whether name is one of the system folder names (case-insensitive).
func IsReserved(name string) bool {
	for _, s := range systemNames {
		if strings.EqualFold(s.name, name) {
			return true
		}
	}
	return false
}

// MapFolders names an address's folders for IMAP. Role folders get
// the standard names. A top-level user folder keeps its Mailflare name unless that
// clashes (case-insensitively) with a name already taken, in which case it gets a
// "u." prefix, repeated until free. The result depends only on the folder set, so it
// is the same after a restart. folders must list parents before children (as
// mailflare.Descendants does); rootID is the address's root mailbox.
func MapFolders(folders []jmap.Mailbox, rootID string) []Folder {
	out := make([]Folder, 0, len(folders))
	taken := map[string]bool{}
	byID := map[string]int{}
	// Role folders first, so they always win their names.
	for _, m := range folders {
		role := deref(m.Role)
		if s, ok := systemNames[role]; ok && deref(m.ParentID) == rootID {
			byID[m.ID] = len(out)
			out = append(out, Folder{ID: m.ID, Name: []string{s.name}, Attr: s.attr, Role: role})
			taken[strings.ToLower(s.name)] = true
		}
	}
	// Then user folders whose names are free, then the clashing ones, so a literal
	// "u.Archive" keeps its name and the clashing "Archive" becomes "u.u.Archive".
	var clashing []jmap.Mailbox
	for _, m := range folders {
		if _, done := byID[m.ID]; done || deref(m.ParentID) != rootID {
			continue
		}
		name := clean(m.Name)
		if taken[strings.ToLower(name)] {
			clashing = append(clashing, m)
			continue
		}
		taken[strings.ToLower(name)] = true
		byID[m.ID] = len(out)
		out = append(out, Folder{ID: m.ID, Name: []string{name}})
	}
	for _, m := range clashing {
		name := clean(m.Name)
		for taken[strings.ToLower(name)] {
			name = "u." + name
		}
		taken[strings.ToLower(name)] = true
		byID[m.ID] = len(out)
		out = append(out, Folder{ID: m.ID, Name: []string{name}})
	}
	// Deeper levels (Mailflare has none today) nest under their parent's IMAP name.
	for _, m := range folders {
		if _, done := byID[m.ID]; done {
			continue
		}
		p, ok := byID[deref(m.ParentID)]
		if !ok {
			continue
		}
		name := append(append([]string{}, out[p].Name...), clean(m.Name))
		byID[m.ID] = len(out)
		out = append(out, Folder{ID: m.ID, Name: name})
	}
	return out
}

// clean makes a Mailflare folder name safe as one IMAP hierarchy level.
func clean(name string) string {
	name = strings.TrimSpace(strings.ReplaceAll(name, Delimiter, "_"))
	if name == "" {
		return "_"
	}
	return name
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
