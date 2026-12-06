package smtpgw

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-smtp"
)

var now = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

func TestPrepare(t *testing.T) {
	const account = "alex@example.com"
	base := "From: Alex <Alex@Example.com>\r\nTo: pat@example.org\r\nSubject: hi\r\nMessage-ID: <m1@client>\r\nDate: Mon, 1 Jun 2026 10:00:00 +0000\r\n\r\nbody\r\n"

	// Nothing to fix: bytes pass through unchanged.
	out, id, err := Prepare([]byte(base), account, []string{"pat@example.org"}, now)
	if err != nil || string(out) != base || id != "<m1@client>" {
		t.Fatalf("clean message: %q %q %v", out, id, err)
	}

	// Envelope recipient not in the headers becomes Bcc; existing Bcc is merged.
	withBcc := strings.Replace(base, "Subject: hi\r\n", "Subject: hi\r\nBcc: old@example.org,\r\n  more@example.org\r\n", 1)
	out, _, err = Prepare([]byte(withBcc), account, []string{"pat@example.org", "Secret@Example.org", "old@example.org"}, now)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.HasPrefix(s, "Bcc: old@example.org, more@example.org, secret@example.org\r\n") || strings.Count(strings.ToLower(s), "bcc:") != 1 {
		t.Fatalf("bcc handling:\n%s", s)
	}
	if !strings.Contains(s, "To: pat@example.org\r\nSubject: hi\r\n") || !strings.HasSuffix(s, "\r\n\r\nbody\r\n") {
		t.Fatalf("other headers or body changed:\n%s", s)
	}

	// Missing Message-ID and Date are added; bare LF is converted.
	out, id, err = Prepare([]byte("From: alex@example.com\nTo: pat@example.org\nSubject: x\n\nhello\n"), account, []string{"pat@example.org"}, now)
	if err != nil {
		t.Fatal(err)
	}
	s = string(out)
	if !strings.HasPrefix(id, "<") || !strings.HasSuffix(id, "@example.com>") || !strings.Contains(s, "Message-ID: "+id+"\r\n") ||
		!strings.Contains(s, "Date: Sun, 06 Dec 2026 12:00:00 +0000\r\n") || strings.Contains(strings.ReplaceAll(s, "\r\n", ""), "\n") || !strings.HasSuffix(s, "\r\n\r\nhello\r\n") {
		t.Fatalf("added headers / CRLF:\n%q", s)
	}

	// Wrong or multiple From, unreadable headers.
	for _, from := range []string{"other@example.com", "alex@example.com, other@example.com", "Alex <alex@example.org>"} {
		_, _, err := Prepare([]byte("From: "+from+"\r\nTo: pat@example.org\r\n\r\nx\r\n"), account, nil, now)
		var se *smtp.SMTPError
		if !errors.As(err, &se) || se.Code != 553 {
			t.Errorf("From %q: %v", from, err)
		}
	}
	if _, _, err := Prepare([]byte("not a header\r\n\r\nx"), account, nil, now); err == nil {
		t.Error("garbage accepted")
	}
}
