# How it works

```
mail apps ──IMAP (993/143)──► gluon IMAP server ─┐
                                                 ├─► per-account local copy ◄── JMAP sync ──► Mailflare
mail apps ──SMTP (465/587)──► SMTP submission ───┘                                              (HTTPS)
```

- **IMAP** is served by [gluon](https://github.com/ProtonMail/gluon), the IMAP engine of Proton Mail Bridge. It
  keeps UIDs, flags and a local message cache. The bridge supplies a *connector* that translates between gluon and
  Mailflare's JMAP API.
- **SMTP** is [go-smtp](https://github.com/emersion/go-smtp). A submitted message is uploaded to Mailflare and sent
  with JMAP `EmailSubmission/set` as the account's identity.
- **Sync.** Per account, the bridge asks Mailflare for changes (`Email/changes`) on a timer and when the webhook
  nudges it, and applies them. The first sync lists everything and saves its progress every 50 messages, so an
  interruption resumes where it stopped. Mailflare rate limits (429) are honoured with backoff.
- **Writes.** Moving, flagging (read, starred), creating, renaming and deleting folders, and deleting messages are
  sent to Mailflare. Appending is accepted for Drafts. Appending to Sent is accepted to store the app's own copy of
  a message the bridge just submitted (Mailflare rebuilds sent mail without attachments, so the app's copy is kept).
- **TLS** comes from certmagic (Let's Encrypt HTTP-01) or from your files.

## Security model

- **No stored passwords.** A mail app logs in with a Mailflare app password. The bridge verifies it with Mailflare
  and keeps it in memory only, to talk to Mailflare for that account. After a restart, the apps' next login brings
  it back. (Until then that account does not sync.)
- **One address per login**, and accounts are isolated from each other. An app password that covers several
  mailboxes only gives the address it logged in as.
- **Login rate limiting** per address, and per connection.
- **Webhook calls** must carry a valid HMAC-SHA256 signature and are rate limited. They are only a nudge to sync
  sooner; their content is never trusted, stored, or logged.
- **The container** runs as an unprivileged user with a read-only root filesystem and no extra capabilities.
- **The local copy** is your mail on disk, unencrypted. Protect the host (disk encryption, access) as you would a
  mail client's cache.

## What the bridge asks of Mailflare

JMAP (RFC 8620/8621): `Mailbox/get`, `Mailbox/set`, `Email/query`, `Email/get`, `Email/changes`, `Email/set`,
`Email/import` (Drafts), `EmailSubmission/set`, blob upload and download. Nothing Mailflare-specific beyond its
JMAP endpoint and app passwords.

## Code layout

| Path | |
|---|---|
| `cmd/bridge` | The program: startup, config and account commands, health endpoint |
| `cmd/jmapprobe` | Diagnostic tool: shows what your Mailflare's JMAP reports (`make probe`) |
| `cmd/fakeflare` | A fake Mailflare for development |
| `internal/imapgw` | gluon connector, sync engine, folders, sent-mail tracking |
| `internal/smtpgw` | SMTP submission |
| `internal/jmap` | JMAP client with rate-limit handling |
| `internal/mailflare` | Mailflare-specific rules on top of JMAP (scope, store) |
| `internal/webhook` | Signed webhook receiver |
| `internal/acmecert`, `internal/tlsfiles` | Certificates |
| `internal/config`, `internal/accounts`, `internal/logfile`, `internal/netlimit` | Settings, account list, log file, rate limiting |
