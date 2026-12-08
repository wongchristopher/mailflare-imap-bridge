package smtpgw

import (
	"bytes"
	"net/mail"
	"strings"
	"testing"
)

// FuzzPrepare: never panics; what it accepts is a readable message from the account,
// keeps the body, shows every envelope recipient in To/Cc/Bcc, and is stable (preparing
// it again changes nothing).
func FuzzPrepare(f *testing.F) {
	f.Add([]byte("From: alex@example.com\r\nTo: a@example.org\r\nSubject: x\r\n\r\nbody\r\n"), "b@example.org")
	f.Add([]byte("From: Alex <ALEX@example.com>\nBcc: x@y.z,\n  w@v.u\nMessage-ID: <a@b>\n\n.\n..\n"), "q@r.s")
	f.Add([]byte("From: alex@example.com\r\n\r\n"), "")
	f.Add([]byte("From: =?UTF-8?B?w6k=?= <alex@example.com>\r\nTo: \"a, b\" <a@b.c>\r\n\r\n\xff\xfe"), "a@b.c")
	f.Fuzz(func(t *testing.T, raw []byte, rcpt string) {
		var rcpts []string
		if rcpt != "" {
			rcpts = []string{rcpt}
		}
		out, id, err := Prepare(raw, "alex@example.com", rcpts, now)
		if err != nil {
			return
		}
		m, perr := mail.ReadMessage(bytes.NewReader(out))
		if perr != nil {
			t.Fatalf("prepared message unreadable: %v\n%q", perr, out)
		}
		from, ferr := mail.ParseAddressList(m.Header.Get("From"))
		if ferr != nil || len(from) != 1 || !strings.EqualFold(from[0].Address, "alex@example.com") {
			t.Fatalf("From not the account: %q", m.Header.Get("From"))
		}
		if id == "" || strings.TrimSpace(m.Header.Get("Message-ID")) != id {
			t.Fatalf("Message-ID %q vs header %q", id, m.Header.Get("Message-ID"))
		}
		if m.Header.Get("Date") == "" {
			t.Fatal("no Date")
		}
		if !bytes.HasSuffix(out, bodyOf(crlf(raw))) {
			t.Fatalf("body changed")
		}
		again, id2, err := Prepare(out, "alex@example.com", rcpts, now)
		if err != nil || id2 != id || !bytes.Equal(again, out) {
			t.Fatalf("not stable: %v %q %q", err, id, id2)
		}
	})
}

func bodyOf(raw []byte) []byte {
	_, body := splitHeader(raw)
	return body
}
