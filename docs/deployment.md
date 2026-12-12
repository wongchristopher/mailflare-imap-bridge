# Deployment

The [README](../README.md) covers the common case. This page covers the details: DNS, firewall, certificates,
sharing a server with a web server, running without Compose, backups and sizing.

## DNS

Give the bridge its own name, such as `imap.example.com`, with an **A record** (and an AAAA record if you use IPv6)
to the server. If your DNS is on Cloudflare, set it to **DNS only** (grey cloud): Cloudflare's proxy cannot carry
IMAP or SMTP. The same name serves IMAP and SMTP, so mail apps need only one.

Do not reuse the name of a server that already receives your mail (your MX host). The bridge is for mail *apps*; it
does not receive mail from the internet. Mailflare keeps doing that.

## Firewall

| Port | Needed for | Open to |
|---|---|---|
| 993 | IMAP over TLS | your mail apps |
| 465, 587 | SMTP submission | your mail apps |
| 143 | IMAP with STARTTLS (optional) | your mail apps |
| 80 | Let's Encrypt certificate (only with `acme_domain`) | the internet |
| 443 | the webhook (only if the bridge serves it) | the internet |

`127.0.0.1:18080` (health and webhook, `HEALTH_BIND` changes it) is never published beyond the server. Check the cloud provider's own firewall too, not
just the one on the machine.

The bridge limits failed logins per address. For more protection, tools like fail2ban can watch its JSON log.

## Certificates

Mail apps, iOS especially, refuse certificates they do not trust. Two ways to get one:

**1. The bridge gets a Let's Encrypt certificate itself.** In `bridge.toml`:

```toml
[tls]
acme_domain    = "imap.example.com"
acme_agree_tos = true
acme_email     = "you@example.com"   # optional
```

It asks for the certificate on start, proves ownership by answering a request on port 80, stores the certificate in
its data volume and renews it automatically. To practise first without rate limits, add `acme_staging = true`
(mail apps will not trust staging certificates; remove it afterwards).

**2. Your own files.** Put `fullchain.pem` and `privkey.pem` in a `tls` folder next to `docker-compose.yml` (a
certificate from certbot, acme.sh, your own CA, or a self-made one for `localhost`). Renewed files are picked up
within an hour without a restart. The container runs as user id 10001, so it must be able to read both files, but nobody else should be able to read
the private key. Keep `fullchain.pem` world-readable (`chmod 644`; it is public) and give the key to that user:

```sh
sudo chown 10001:10001 tls/privkey.pem
sudo chmod 600 tls/privkey.pem
```

Do not `chmod 644` the key: that lets every user on the host read it. With certbot, copy the files out of
`/etc/letsencrypt/live/<name>/` (those are links to `archive/`) into `tls/` and apply the same ownership in your
renewal hook. On Docker Desktop and Colima, file ownership is not passed into the VM, so the container can read the
key either way; keep it `600` on the host.

### A web server already uses port 80

Let's Encrypt must reach the bridge on port 80, but your web server owns it. Publish the bridge's challenge port on
the local machine instead, in `.env`:

```
ACME_HTTP_BIND=127.0.0.1:1080
```

and have the web server pass only the challenge path for the bridge's name through to it.

Caddy:

```
http://imap.example.com {
    handle /.well-known/acme-challenge/* {
        reverse_proxy 127.0.0.1:1080
    }
    respond 404
}
```

nginx:

```
server {
    listen 80;
    server_name imap.example.com;
    location /.well-known/acme-challenge/ { proxy_pass http://127.0.0.1:1080; }
    location / { return 404; }
}
```

Do not also add an https site for the same name in the web server; it would fetch a competing certificate. The
bridge only listens on the challenge port while a challenge is running, so a `502` on that path at other times is
normal.

## Running without Docker Compose

```sh
docker run -d --name mailflare-imap-bridge --restart unless-stopped \
  -p 993:1993 -p 465:1465 -p 587:1587 -p 143:1143 -p 80:1080 -p 127.0.0.1:18080:8080 \
  -v mailflare-imap-bridge-data:/data \
  -v "$PWD/bridge.toml":/config/bridge.toml:ro \
  --read-only --tmpfs /tmp --cap-drop ALL --security-opt no-new-privileges \
  --memory 256m \
  ghcr.io/wongchristopher/mailflare-imap-bridge:latest
```

(Add `-v "$PWD/tls":/tls:ro` if you use your own certificate files.)

## Data, backups and updates

- The volume `bridge-data` (`/data`) holds the bridge's local index and copy of your mail, its list of extra
  accounts, and its Let's Encrypt certificate. **Your mail itself is in Mailflare.** Losing the volume costs a
  resync (and mail apps re-download their copies), nothing more. Back it up if you want to avoid that; stop the
  container first for a consistent copy.
- Update: `docker compose pull && docker compose up -d`. Pin a version instead of `latest` by changing the image tag
  in `docker-compose.yml` (for example `:0.1.0`).
- Mail apps keep working across restarts; they reconnect by themselves.

## Sizing

| | |
|---|---|
| Memory | 20 to 50 MB normally; allow 128 to 256 MB while a large mailbox is copied for the first time. |
| CPU | A first sync is a short burst; afterwards almost nothing. |
| Disk | About the size of your mail (the bridge keeps a local copy of every message). |
| Network | Small. The bridge polls Mailflare every 20 s (60 s with the webhook). |

If memory is tight, add swap before lowering the limit; the cache is on disk, not in RAM.

## Mailflare rate limits

If Mailflare answers "429 Too Many Requests" (for instance while a big mailbox is first copied), the bridge slows
down, honours the server's `Retry-After`, and carries on by itself. The log says "Mailflare is rate limiting". No
action is needed. Cloudflare's paid Workers plan comfortably covers the bridge's polling; the free plan's request
limit can be reached with several large mailboxes, in which case raise `poll_interval` or use the webhook.

## Several people or several mailboxes

One bridge can serve any number of addresses of the same Mailflare. Each address logs in with its own app password
(or one that covers them all). Every address is isolated from the others.
