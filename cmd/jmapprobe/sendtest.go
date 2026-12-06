package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"strings"
	"time"

	"mailflare-imap-bridge/internal/jmap"
)

// sendTest does a real send along the bridge's own path:
// upload raw MIME -> Email/import into Drafts -> EmailSubmission/set, then compares
// the draft, the Sent copy and the delivered copy with what was uploaded. It only
// ever sends to the probed address itself.
func (p *prober) sendTest(ctx context.Context) error {
	addr := p.scope.Address
	fmt.Printf("\n== send test: %s -> %s (itself)\n", addr, addr)

	using := []string{jmap.CapCore, jmap.CapMail, jmap.CapSubmission}
	var ids jmap.GetResponse[struct {
		ID    string `json:"id"`
		Email string `json:"email"`
	}]
	inv, _ := jmap.NewCall("Identity/get", "i", map[string]any{"accountId": p.acct})
	resp, err := p.c.Call(ctx, using, inv)
	if err != nil {
		return err
	}
	if err := resp.Decode("i", &ids); err != nil {
		return err
	}
	identity := ""
	for _, id := range ids.List {
		if strings.EqualFold(id.Email, addr) {
			identity = id.ID
		}
	}
	if identity == "" {
		return fmt.Errorf("no Identity for %s (%d identities)", addr, len(ids.List))
	}
	drafts, inbox := "", p.inbox
	for _, f := range p.folders {
		if deref(f.Role) == "drafts" {
			drafts = f.ID
		}
	}
	if drafts == "" {
		return fmt.Errorf("no drafts folder")
	}

	stamp := time.Now().UTC().Format("20060102T150405Z")
	raw, attach, img := buildTestMessage(addr, stamp)
	orig := analyze(raw)
	fmt.Printf("original: %d bytes, Message-ID %s, %d parts\n", len(raw), orig.messageID, len(orig.parts))

	up, err := p.c.Upload(ctx, p.acct, "message/rfc822", raw)
	if err != nil {
		return err
	}
	var imp struct {
		Created    map[string]struct{ ID, BlobID string } `json:"created"`
		NotCreated map[string]jmap.MethodError            `json:"notCreated"`
	}
	inv, _ = jmap.NewCall("Email/import", "im", map[string]any{"accountId": p.acct, "emails": map[string]any{
		"t1": map[string]any{"blobId": up.BlobID, "mailboxIds": map[string]bool{drafts: true}, "keywords": map[string]bool{"$draft": true, "$seen": true}},
	}})
	if resp, err = p.c.Call(ctx, using, inv); err != nil {
		return err
	}
	if err := resp.Decode("im", &imp); err != nil {
		return err
	}
	if e, ok := imp.NotCreated["t1"]; ok {
		return fmt.Errorf("Email/import refused: %s", e.Error())
	}
	draftID := imp.Created["t1"].ID
	draft, err := p.fetchCopy(ctx, draftID)
	if err != nil {
		return fmt.Errorf("draft: %w", err)
	}
	report("draft (Email/import)", orig, draft, attach, img)

	var sub struct {
		Created    map[string]struct{ ID, EmailID string } `json:"created"`
		NotCreated map[string]jmap.MethodError             `json:"notCreated"`
	}
	inv, _ = jmap.NewCall("EmailSubmission/set", "s", map[string]any{"accountId": p.acct, "create": map[string]any{
		"s1": map[string]any{"identityId": identity, "emailId": draftID},
	}})
	if resp, err = p.c.Call(ctx, using, inv); err != nil {
		return err
	}
	if err := resp.Decode("s", &sub); err != nil {
		return err
	}
	if e, ok := sub.NotCreated["s1"]; ok {
		return fmt.Errorf("EmailSubmission/set refused: %s", e.Error())
	}
	sentID := sub.Created["s1"].EmailID
	fmt.Printf("submitted: draft %s -> sent email %s\n", draftID, sentID)

	var sent *copyInfo
	for i := 0; i < 12 && sent == nil; i++ {
		time.Sleep(5 * time.Second)
		if c, err := p.fetchCopy(ctx, sentID); err == nil {
			sent = c
		}
	}
	if sent == nil {
		fmt.Println("sent copy: not retrievable within 60 s")
	} else {
		report("sent copy", orig, sent, attach, img)
	}

	var inbound *copyInfo
	for i := 0; i < 36 && inbound == nil; i++ {
		time.Sleep(5 * time.Second)
		var qr jmap.QueryResponse
		if err := p.call(ctx, "Email/query", map[string]any{
			"filter": map[string]any{"inMailbox": inbox},
			"sort":   []map[string]any{{"property": "receivedAt", "isAscending": false}},
			"limit":  10,
		}, &qr); err != nil {
			continue
		}
		emails, _, err := p.getEmails(ctx, qr.IDs)
		if err != nil {
			continue
		}
		for id, e := range emails {
			if strings.Contains(e.Subject, stamp) && id != sentID {
				inbound, _ = p.fetchCopy(ctx, id)
			}
		}
	}
	if inbound == nil {
		fmt.Println("delivered copy: not in Inbox within 3 min")
	} else {
		report("delivered copy (Inbox)", orig, inbound, attach, img)
	}
	return nil
}

type copyInfo struct {
	id, folder string
	jmapSize   int64
	raw        []byte
	mime       mimeInfo
}

func (p *prober) fetchCopy(ctx context.Context, id string) (*copyInfo, error) {
	emails, _, err := p.getEmails(ctx, []string{id})
	if err != nil {
		return nil, err
	}
	e, ok := emails[id]
	if !ok {
		return nil, fmt.Errorf("%s not found", id)
	}
	body, err := p.c.Download(ctx, p.acct, e.BlobID)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	raw, err := io.ReadAll(body)
	if err != nil {
		return nil, err
	}
	return &copyInfo{id: id, folder: p.folderOf(e), jmapSize: e.Size, raw: raw, mime: analyze(raw)}, nil
}

type partInfo struct {
	ctype, disposition, filename, cid string
	size                              int
	sum                               [32]byte
}

type mimeInfo struct {
	messageID, xTest, subject string
	dkim                      bool
	parts                     []partInfo
	err                       error
}

func analyze(raw []byte) mimeInfo {
	var mi mimeInfo
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		mi.err = err
		return mi
	}
	mi.messageID = msg.Header.Get("Message-ID")
	mi.xTest = msg.Header.Get("X-Bridge-Test")
	mi.subject = msg.Header.Get("Subject")
	mi.dkim = msg.Header.Get("DKIM-Signature") != ""
	mi.err = walk(textproto(msg.Header), msg.Body, &mi.parts)
	return mi
}

type header interface{ Get(string) string }

func textproto(h mail.Header) header { return h }

func walk(h header, body io.Reader, out *[]partInfo) error {
	ct, params, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil {
		ct = "text/plain"
	}
	if strings.HasPrefix(ct, "multipart/") {
		mr := multipart.NewReader(body, params["boundary"])
		for {
			part, err := mr.NextRawPart()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if err := walk(part.Header, part, out); err != nil {
				return err
			}
		}
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if strings.EqualFold(strings.TrimSpace(h.Get("Content-Transfer-Encoding")), "base64") {
		dec, err := base64.StdEncoding.DecodeString(strings.Map(func(r rune) rune {
			if r == '\r' || r == '\n' || r == ' ' {
				return -1
			}
			return r
		}, string(data)))
		if err == nil {
			data = dec
		}
	}
	disp, dparams, _ := mime.ParseMediaType(h.Get("Content-Disposition"))
	name := dparams["filename"]
	if name == "" {
		name = params["name"]
	}
	*out = append(*out, partInfo{ctype: ct, disposition: disp, filename: name, cid: h.Get("Content-ID"), size: len(data), sum: sha256.Sum256(data)})
	return nil
}

func report(label string, orig mimeInfo, c *copyInfo, attach, img []byte) {
	m := c.mime
	fmt.Printf("\n-- %s: id %s in %s, %d raw bytes (JMAP size %d)\n", label, c.id, c.folder, len(c.raw), c.jmapSize)
	if m.err != nil {
		fmt.Printf("   MIME parse error: %v\n", m.err)
	}
	fmt.Printf("   Message-ID kept: %v (%s)\n", m.messageID == orig.messageID, m.messageID)
	fmt.Printf("   X-Bridge-Test header kept: %v   subject kept: %v   DKIM-Signature: %v\n", m.xTest != "", m.subject == orig.subject, m.dkim)
	attSum, imgSum := sha256.Sum256(attach), sha256.Sum256(img)
	var attOK, imgOK bool
	for _, pt := range m.parts {
		fmt.Printf("   part %-26s disp=%-10s name=%-20q cid=%-14s %6d bytes\n", pt.ctype, pt.disposition, pt.filename, pt.cid, pt.size)
		attOK = attOK || pt.sum == attSum
		if pt.sum == imgSum {
			imgOK = true
			fmt.Printf("     inline image: cid %q (original <dot@bridge.test>), disposition %q\n", pt.cid, pt.disposition)
		}
	}
	fmt.Printf("   attachment bytes intact: %v   inline image bytes intact: %v   parts %d (original %d)\n", attOK, imgOK, len(m.parts), len(orig.parts))
}

func buildTestMessage(addr, stamp string) (raw, attach, img []byte) {
	attach = make([]byte, 20*1024)
	for i := range attach {
		attach[i] = byte(i*31 + 7)
	}
	img, _ = base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==")
	domain := addr[strings.LastIndex(addr, "@")+1:]
	b64 := func(b []byte) string {
		s := base64.StdEncoding.EncodeToString(b)
		var out strings.Builder
		for len(s) > 76 {
			out.WriteString(s[:76] + "\r\n")
			s = s[76:]
		}
		out.WriteString(s + "\r\n")
		return out.String()
	}
	msg := strings.Join([]string{
		"From: " + addr,
		"To: " + addr,
		"Subject: mailflare-imap-bridge send test " + stamp,
		"Date: " + time.Now().Format(time.RFC1123Z),
		"Message-ID: <bridge-sendtest-" + stamp + "@" + domain + ">",
		"X-Bridge-Test: " + stamp,
		"MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="mix"`,
		"",
		"--mix",
		`Content-Type: multipart/related; boundary="rel"`,
		"",
		"--rel",
		`Content-Type: multipart/alternative; boundary="alt"`,
		"",
		"--alt",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"Send test from mailflare-imap-bridge. Safe to delete.",
		"--alt",
		"Content-Type: text/html; charset=utf-8",
		"",
		`<p>Send test from mailflare-imap-bridge. Safe to delete.</p><img src="cid:dot@bridge.test" alt="dot">`,
		"--alt--",
		"--rel",
		`Content-Type: image/png; name="dot.png"`,
		"Content-ID: <dot@bridge.test>",
		`Content-Disposition: inline; filename="dot.png"`,
		"Content-Transfer-Encoding: base64",
		"",
		strings.TrimRight(b64(img), "\r\n"),
		"--rel--",
		"--mix",
		`Content-Type: application/octet-stream; name="test-attachment.bin"`,
		`Content-Disposition: attachment; filename="test-attachment.bin"`,
		"Content-Transfer-Encoding: base64",
		"",
		strings.TrimRight(b64(attach), "\r\n"),
		"--mix--",
		"",
	}, "\r\n")
	return []byte(msg), attach, img
}
