package mailflaretest

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"math/rand/v2"
	"strings"
)

// Fixture is a realistic message a mail app would submit, for MIME round-trip tests.
type Fixture struct {
	Name      string
	Raw       []byte
	MessageID string // "" if the message has none
	// Binary maps attachment names to the SHA-256 of their decoded bytes.
	Binary map[string][32]byte
}

// Binary returns n deterministic pseudo-random bytes (all 256 values occur).
func Binary(n int, seed uint64) []byte {
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

// b64 wraps base64 at 76 columns with CRLF, as MIME requires.
func b64(data []byte) string {
	enc := base64.StdEncoding.EncodeToString(data)
	var sb strings.Builder
	for len(enc) > 76 {
		sb.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	sb.WriteString(enc + "\r\n")
	return sb.String()
}

func crlf(s string) []byte { return []byte(strings.ReplaceAll(s, "\n", "\r\n")) }

// Fixtures returns the MIME shapes mail apps produce, sent from the address from.
func Fixtures(from string) []Fixture {
	pdf := Binary(300<<10, 1)
	png := Binary(2<<10, 2)
	head := func(id, subject string) string {
		return fmt.Sprintf("From: Alex Example <%s>\nTo: Pat <pat@example.org>, \"Doe, Jane\" <jane@example.org>\nCc: team@example.org, boss@example.org\nSubject: %s\nDate: Mon, 1 Jun 2026 10:00:00 +0000\nMessage-ID: <%s>\nMIME-Version: 1.0\n", from, subject, id)
	}
	var out []Fixture

	out = append(out, Fixture{Name: "alternative", MessageID: "<alt@client.example>", Raw: crlf(head("alt@client.example", "multipart/alternative") +
		"Content-Type: multipart/alternative; boundary=\"alt-b\"\n\n" +
		"--alt-b\nContent-Type: text/plain; charset=utf-8\nContent-Transfer-Encoding: quoted-printable\n\nHello =E2=9C=93 plain\n" +
		"--alt-b\nContent-Type: text/html; charset=utf-8\n\n<p>Hello &#10003; <b>html</b></p>\n--alt-b--\n")})

	nested := head("nested@client.example", "nested with inline image and attachment") +
		"Content-Type: multipart/mixed; boundary=\"mix\"\n\n" +
		"--mix\nContent-Type: multipart/related; boundary=\"rel\"; type=\"multipart/alternative\"\n\n" +
		"--rel\nContent-Type: multipart/alternative; boundary=\"alt\"\n\n" +
		"--alt\nContent-Type: text/plain; charset=us-ascii\n\nSee the logo.\n" +
		"--alt\nContent-Type: text/html; charset=us-ascii\n\n<p>See <img src=\"cid:logo@client.example\"></p>\n--alt--\n" +
		"--rel\nContent-Type: image/png\nContent-ID: <logo@client.example>\nContent-Disposition: inline; filename=logo.png\nContent-Transfer-Encoding: base64\n\n" +
		strings.ReplaceAll(b64(png), "\r\n", "\n") + "--rel--\n" +
		"--mix\nContent-Type: application/pdf; name=\"report.pdf\"\nContent-Disposition: attachment; filename=\"report.pdf\"\nContent-Transfer-Encoding: base64\n\n" +
		strings.ReplaceAll(b64(pdf), "\r\n", "\n") + "--mix--\n"
	out = append(out, Fixture{Name: "nested", MessageID: "<nested@client.example>", Raw: crlf(nested),
		Binary: map[string][32]byte{"report.pdf": sha256.Sum256(pdf), "logo.png": sha256.Sum256(png)}})

	uni := fmt.Sprintf("From: =?UTF-8?B?%s?= <%s>\nTo: =?UTF-8?Q?Z=C3=B6e?= <zoe@example.org>\nSubject: =?UTF-8?B?%s?=\nDate: Mon, 1 Jun 2026 10:00:00 +0000\nMessage-ID: <uni@client.example>\nMIME-Version: 1.0\n",
		base64.StdEncoding.EncodeToString([]byte("Chrís Ëxample")), from, base64.StdEncoding.EncodeToString([]byte("Grüße ✓ 日本語 🎉"))) +
		"Content-Type: multipart/mixed; boundary=\"u\"\n\n--u\nContent-Type: text/plain; charset=utf-8\nContent-Transfer-Encoding: 8bit\n\nGrüße, 日本語 ✓\n" +
		"--u\nContent-Type: text/plain; charset=utf-8\nContent-Disposition: attachment; filename*=UTF-8''%E2%9C%93-%C3%BCbersicht.txt\nContent-Transfer-Encoding: base64\n\n" +
		strings.ReplaceAll(b64([]byte("Übersicht ✓\n")), "\r\n", "\n") + "--u--\n"
	out = append(out, Fixture{Name: "unicode", MessageID: "<uni@client.example>", Raw: crlf(uni)})

	// Raw UTF-8 in headers (no RFC 2047), as some apps send with SMTPUTF8 or by mistake.
	out = append(out, Fixture{Name: "utf8-headers", MessageID: "<utf8@client.example>", Raw: crlf(
		"From: Chrís <" + from + ">\nTo: Zoë <zoe@example.org>\nSubject: Grüße ✓\nDate: Mon, 1 Jun 2026 10:00:00 +0000\nMessage-ID: <utf8@client.example>\nMIME-Version: 1.0\nContent-Type: text/plain; charset=utf-8\n\nHallo 🎉\n")})

	// A signed message: the signed part must reach Mailflare byte for byte.
	signedPart := "Content-Type: text/plain; charset=us-ascii\nContent-Transfer-Encoding: 7bit\n\nThis text is signed.\n.leading dot line\n..two dots\n  trailing spaces   \n"
	out = append(out, Fixture{Name: "signed", MessageID: "<signed@client.example>", Raw: crlf(head("signed@client.example", "signed") +
		"Content-Type: multipart/signed; protocol=\"application/pgp-signature\"; micalg=pgp-sha256; boundary=\"sig\"\n\n" +
		"--sig\n" + signedPart + "--sig\nContent-Type: application/pgp-signature; name=\"signature.asc\"\n\n-----BEGIN PGP SIGNATURE-----\n\niQEzBAEBCAAdFiEE\n=abcd\n-----END PGP SIGNATURE-----\n--sig--\n")})

	// SMTP transparency: lines that start with dots, a lone dot inside the body.
	out = append(out, Fixture{Name: "dots", MessageID: "<dots@client.example>", Raw: crlf(head("dots@client.example", "dots") +
		"Content-Type: text/plain\n\n.\n..\n.hidden\nend.\n. \n")})
	return out
}

// SignedPart returns the bytes between the first two boundary lines of a
// multipart/signed fixture (what the signature covers).
func SignedPart(raw []byte) []byte {
	i := bytes.Index(raw, []byte("\r\n--sig\r\n"))
	if i < 0 {
		return nil
	}
	rest := raw[i+len("\r\n--sig\r\n"):]
	j := bytes.Index(rest, []byte("\r\n--sig"))
	if j < 0 {
		return nil
	}
	return rest[:j]
}
