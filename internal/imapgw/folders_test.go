package imapgw

import (
	"fmt"
	"testing"

	"mailflare-imap-bridge/internal/jmap"
)

func mb(id, name, role, parent string) jmap.Mailbox {
	m := jmap.Mailbox{ID: id, Name: name}
	if role != "" {
		m.Role = &role
	}
	if parent != "" {
		m.ParentID = &parent
	}
	return m
}

func TestMapFolders(t *testing.T) {
	in := []jmap.Mailbox{
		mb("i", "Inbox", "inbox", "r"),
		mb("u1", "Archive", "", "r"), // clashes with the archive role, listed before it
		mb("a", "Archive", "archive", "r"),
		mb("j", "Spam", "junk", "r"),
		mb("u2", "u.Archive", "", "r"), // literal name wins over the prefixed clash
		mb("u3", "spam", "", "r"),      // no clash: the junk role is called Junk
		mb("u4", "inbox", "", "r"),
		mb("u5", "a/b", "", "r"),
		mb("c1", "Child", "", "u3"),
		mb("x", "Other root's", "inbox", "other"),
	}
	got := map[string]string{}
	for _, f := range MapFolders(in, "r") {
		got[f.ID] = fmt.Sprintf("%v %s", f.Name, f.Attr)
	}
	want := map[string]string{
		"i":  "[INBOX] ",
		"a":  `[Archive] \Archive`,
		"j":  `[Junk] \Junk`,
		"u1": "[u.u.Archive] ",
		"u2": "[u.Archive] ",
		"u3": "[spam] ",
		"u4": "[u.inbox] ",
		"u5": "[a_b] ",
		"c1": "[spam Child] ",
	}
	if len(got) != len(want) {
		t.Errorf("got %d folders, want %d: %v", len(got), len(want), got)
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s: got %q, want %q", id, got[id], w)
		}
	}
	if !IsReserved("junk") || IsReserved("Spam") {
		t.Error("IsReserved")
	}
}
