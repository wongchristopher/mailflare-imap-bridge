# Troubleshooting

First look at what the bridge says:

```sh
docker compose logs --tail 100 bridge
docker compose exec bridge wget -qO- http://127.0.0.1:8080/healthz
docker compose exec bridge bridge config show
```

## The bridge will not start

| The log says | What to do |
|---|---|
| `mailflare_url ... is required` | Set `mailflare_url` in `bridge.toml`, e.g. `"https://mail.example.com"`. |
| `no usable TLS certificate` | Set `tls.acme_domain` and `tls.acme_agree_tos = true`, **or** put `fullchain.pem` and `privkey.pem` in the `tls` folder. |
| `set tls.acme_agree_tos = true` | You chose a Let's Encrypt certificate but did not accept its terms. |
| `unknown field` / a TOML error | A setting name is mistyped. Misspelt settings are errors on purpose; check against `bridge.example.toml`. |
| `port is already allocated` or `address already in use` | Another program or container already uses that port (often a mail server, or an older copy of this bridge: `docker ps`). Stop it, or change the left-hand number of that port in `docker-compose.yml`, for example `"2993:1993"` (for port 80 use `ACME_HTTP_BIND`). Mail apps then use the new port. |
| the container keeps restarting, nothing in the log | `docker compose config` shows whether `bridge.toml` is found; the file must exist next to `docker-compose.yml` before starting. |

## The mail app cannot connect

1. **From outside the server**, check the port is open: `nc -vz imap.example.com 993` (or `openssl s_client -connect imap.example.com:993`).
   If that fails: DNS (is it **DNS only** in Cloudflare?), the server's firewall, the provider's firewall.
2. `openssl s_client -connect imap.example.com:993 -servername imap.example.com </dev/null` should show a
   certificate for your name from "Let's Encrypt". If it shows nothing or a different name, the certificate has not
   been issued yet: see the next section.
3. A **self-made certificate** is only trusted by devices you installed it on. Phones need a real certificate.
4. Use the **full email address** as the user name, not just the part before the `@`.
5. **"Connection Insecure" or an untrusted-certificate warning** with a certificate you made yourself: your computer
   has not been told to trust it. Do the trust step in the README (for macOS, `sudo security add-trusted-cert ...`), then
   quit and reopen the mail app and try again.
6. **Works with `127.0.0.1` but not with `localhost`** (typical on a Mac running Docker): the app resolved `localhost`
   to the IPv6 address `::1`, which Docker for Mac accepts but does not serve. Use `127.0.0.1` as the server name.

## The certificate is not issued (Let's Encrypt)

- The log shows why. Common causes: the DNS name does not point at this server yet; port 80 is closed or used by a
  web server (see [deployment.md](deployment.md#a-web-server-already-uses-port-80)); the name is Cloudflare-proxied.
- Let's Encrypt allows only a few failed attempts per hour. While fixing things, set `acme_staging = true`, restart,
  and when the log shows success, remove it and restart again.
- Test the challenge path from outside: `curl -i http://imap.example.com/.well-known/acme-challenge/test` should
  answer `404` from the bridge, or `502` when no challenge is running behind a web server. A timeout means port 80
  is not reaching the bridge.

## "Login failed" / "authentication failed"

- The password must be a **Mailflare app password**, not your Mailflare login password. Make one under
  **Settings → App passwords**.
- Spaces in the app password are ignored, so pasting it as shown works.
- The user name is the full address and the address must be in `accounts` (`docker compose exec bridge bridge accounts list`).
- The app password must cover that mailbox. Check in Mailflare which mailboxes it was made for.
- App passwords stop working when the Mailflare password or two-factor settings change; make a new one.
- Too many wrong attempts lock an address out briefly. Wait a few minutes.

## The mailbox is empty, or old mail is missing

- The first copy of a big mailbox takes time (about 10 messages a second). `docker compose logs -f bridge` shows
  progress. The app fills in while it runs.
- Folders are flat, so look for names like `u.Trash` or folders from an import.
- Some apps only show recent mail by default (a "sync last 30 days" setting).
- To resync an address from scratch: remove it from `accounts`, wait for the log to say it was deleted, add it back.

## New mail takes a while to appear

By default the bridge asks Mailflare for changes every 20 seconds, 60 with the webhook on. Turn on the
[webhook](webhook.md) to see mail within a second. Apps that use IMAP IDLE (most do) are told straight away once
the bridge notices.

## Sending fails

- Use port 465 with SSL/TLS, or 587 with STARTTLS, and the same user name and app password as for receiving.
- "The sender must be ...": the From address must be the account's own address.
- A message over Mailflare's size limit is refused.
- A send Mailflare accepted but its email provider rejected shows up in the log as "Mailflare could not send a
  message it had accepted" (with the webhook's `message.failed` event on). Your app cannot be told after the fact.

## Mailflare is rate limiting

"Mailflare is rate limiting; waiting" is expected during the first copy of large mailboxes. The bridge slows down
and continues. Nothing to fix.

## Reporting a problem

Open an issue with the bridge's version (`/healthz`), the relevant log lines and what your mail app is. **Never
paste app passwords or the webhook secret.** Do not turn on `imap_trace` for a report without removing passwords
and message contents from the output first.
