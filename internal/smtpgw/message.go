// Package smtpgw is the SMTP submission server: mail apps send through it with their
// Mailflare app password, and it hands the message to Mailflare.
package smtpgw

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-smtp"
)

func smtpErr(code int, enhanced smtp.EnhancedCode, msg string) *smtp.SMTPError {
	return &smtp.SMTPError{Code: code, EnhancedCode: enhanced, Message: msg}
}

// Prepare turns what a client sent into what the bridge submits to Mailflare, and
// returns the message's Message-ID.
//
// Mailflare sends from the mailbox's own address whatever the From header says, and
// sends only to the To/Cc/Bcc it finds in the headers; it ignores the SMTP envelope.
// So Prepare refuses a From that isn't account (otherwise the sender would be
// rewritten behind the client's back), and adds a Bcc header for envelope
// recipients the headers don't show (otherwise they would never get the mail). It
// also makes sure the message has a Message-ID and a Date, and uses CRLF line ends.
func Prepare(raw []byte, account string, rcpts []string, now time.Time) (out []byte, messageID string, err error) {
	raw = crlf(raw)
	fields, body := splitHeader(raw)
	msg, perr := mail.ReadMessage(bytes.NewReader(raw))
	if perr != nil {
		return nil, "", smtpErr(554, smtp.EnhancedCode{5, 6, 0}, "Cannot read the message headers: "+perr.Error())
	}

	from, ferr := mail.ParseAddressList(msg.Header.Get("From"))
	if ferr != nil || len(from) != 1 || !strings.EqualFold(from[0].Address, account) {
		return nil, "", smtpErr(553, smtp.EnhancedCode{5, 7, 1}, "The From header must be "+account+": Mailflare sends as the mailbox's own address")
	}

	shown := map[string]bool{}
	var bcc []string
	for _, h := range []string{"To", "Cc", "Bcc"} {
		list, _ := mail.ParseAddressList(msg.Header.Get(h))
		for _, a := range list {
			shown[strings.ToLower(a.Address)] = true
			if h == "Bcc" {
				bcc = append(bcc, strings.ToLower(a.Address))
			}
		}
	}
	extra := false
	for _, r := range rcpts {
		if !ValidRecipient(r) {
			return nil, "", smtpErr(501, smtp.EnhancedCode{5, 1, 3}, "Bad recipient address syntax: "+r)
		}
		r = strings.ToLower(strings.TrimSpace(r))
		if !shown[r] {
			shown[r] = true
			bcc = append(bcc, r)
			extra = true
		}
	}

	messageID = strings.TrimSpace(msg.Header.Get("Message-ID"))
	var prepend []string
	if messageID == "" {
		id := make([]byte, 12)
		rand.Read(id)
		domain := account[strings.LastIndex(account, "@")+1:]
		messageID = "<" + hex.EncodeToString(id) + "@" + domain + ">"
		prepend = append(prepend, "Message-ID: "+messageID)
	}
	if msg.Header.Get("Date") == "" {
		prepend = append(prepend, "Date: "+now.Format(time.RFC1123Z))
	}
	if extra {
		fields = slices.DeleteFunc(fields, func(f []byte) bool { return headerName(f) == "bcc" })
		prepend = append(prepend, "Bcc: "+strings.Join(bcc, ", "))
	}
	if len(prepend) == 0 {
		return raw, messageID, nil
	}
	var b bytes.Buffer
	for _, p := range prepend {
		b.WriteString(p + "\r\n")
	}
	for _, f := range fields {
		b.Write(f)
	}
	b.WriteString("\r\n")
	b.Write(body)
	return b.Bytes(), messageID, nil
}

// crlf converts bare LF line ends to CRLF.
func crlf(b []byte) []byte {
	if !bytes.Contains(bytes.ReplaceAll(b, []byte("\r\n"), nil), []byte("\n")) {
		return b
	}
	return bytes.ReplaceAll(bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")), []byte("\n"), []byte("\r\n"))
}

// splitHeader splits a CRLF message into its header fields (each with its folded
// continuation lines and trailing CRLF) and the body after the blank line. A last line
// without CRLF (a message that is all header) gets one.
func splitHeader(raw []byte) (fields [][]byte, body []byte) {
	rest := raw
	for len(rest) > 0 {
		var line []byte
		if end := bytes.Index(rest, []byte("\r\n")); end == 0 { // blank line: end of the header
			return fields, rest[2:]
		} else if end < 0 {
			line, rest = append(slices.Clone(rest), '\r', '\n'), nil
		} else {
			line, rest = slices.Clone(rest[:end+2]), rest[end+2:]
		}
		if (line[0] == ' ' || line[0] == '\t') && len(fields) > 0 {
			fields[len(fields)-1] = append(fields[len(fields)-1], line...)
		} else {
			fields = append(fields, line)
		}
	}
	return fields, nil
}

// ValidRecipient reports whether an envelope recipient is an address Mailflare can be
// given in a Bcc header.
func ValidRecipient(r string) bool {
	// ParseAddress accepts exactly one address, so a list ("a@x, b@y") fails; separators
	// inside a quoted local part ("last,first"@x) are part of that one address. A display
	// name or comment is not an envelope address.
	a, err := mail.ParseAddress(strings.TrimSpace(r))
	return err == nil && a.Name == "" && strings.Contains(a.Address, "@") && !strings.ContainsAny(r, "\r\n")
}

func headerName(field []byte) string {
	name, _, _ := strings.Cut(string(field), ":")
	return strings.ToLower(strings.TrimSpace(name))
}
