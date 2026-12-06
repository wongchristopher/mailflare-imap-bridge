# Configuration

Settings live in **`bridge.toml`**. Any setting can instead be given as an **environment variable**; a variable
beats the file, and the file beats the default. Put variables in a file named `.env` next to `docker-compose.yml`.

```sh
docker compose exec bridge bridge config show      # every setting in effect, and where it came from
```

Only the `accounts` list is picked up while the bridge runs. After any other change, `docker compose restart`.

## Settings

| `bridge.toml` | Environment variable | Default | What it does |
|---|---|---|---|
| `mailflare_url` | `MAILFLARE_URL` | *(required)* | Address of your Mailflare install. `https://`, no trailing slash. |
| `accounts` | | `[]` | The mail addresses to serve. Also see `bridge accounts` below. |
| `public_host` | `BRIDGE_PUBLIC_HOST` | the ACME domain | The name apps use. Only used to print instructions (`bridge webhook`). |
| `removal_grace` | `BRIDGE_REMOVAL_GRACE` | `2m` | How long after removing an address before its local copy is deleted. `0` deletes at once. |
| `poll_interval` | `BRIDGE_POLL_INTERVAL` | `20s` (`60s` with the webhook) | How often to ask Mailflare for changes. At least `5s`. |
| `log_level` | `BRIDGE_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`. |
| `log_file` | `BRIDGE_LOG_FILE` | *(none)* | Also write the log to this file (inside the container, e.g. `/data/bridge.log`). Rolled at 5 MB, one old copy kept. |
| **`[tls]`** | | | How the bridge gets its certificate. Use `acme_domain` **or** your own files. |
| `tls.acme_domain` | `BRIDGE_ACME_DOMAIN` | *(none)* | Get a free Let's Encrypt certificate for this name. Needs port 80 reachable. |
| `tls.acme_agree_tos` | `BRIDGE_ACME_AGREE_TOS` | `false` | Must be `true` to use ACME: you accept the certificate authority's terms. |
| `tls.acme_email` | `BRIDGE_ACME_EMAIL` | *(none)* | Optional: where Let's Encrypt sends expiry warnings. |
| `tls.acme_staging` | `BRIDGE_ACME_STAGING` | `false` | Use Let's Encrypt's test service (untrusted certificates, no rate limits). For practising. |
| `tls.acme_http_port` | `BRIDGE_ACME_HTTP_PORT` | `1080` | The port inside the container that answers the challenge. |
| `tls.acme_ca`, `tls.acme_ca_root` | `BRIDGE_ACME_CA`, `BRIDGE_ACME_CA_ROOT` | *(none)* | Use another ACME service (testing, or a private CA). |
| `tls.cert_file`, `tls.key_file` | `BRIDGE_TLS_CERT`, `BRIDGE_TLS_KEY` | `/tls/fullchain.pem`, `/tls/privkey.pem` | Your own certificate files. Renewed files are picked up within an hour, no restart. |
| **`[webhook]`** | | | See [webhook.md](webhook.md). |
| `webhook.secret` | `BRIDGE_WEBHOOK_SECRET` | *(none)* | The `whsec_...` secret Mailflare shows when you create the webhook. Turns the webhook on. Prefer the environment variable. |
| `webhook.https_addr` | `BRIDGE_WEBHOOK_HTTPS_ADDR` | *(none)* | Serve the webhook over HTTPS from the bridge itself, e.g. `:1443`. |
| **`[listen]`** | | | Addresses *inside the container*. `docker-compose.yml` maps the public ports onto them. |
| `listen.imaps` | `BRIDGE_IMAP_ADDR` | `:1993` | IMAP over TLS (public port 993). |
| `listen.imap_starttls` | `BRIDGE_IMAP_STARTTLS_ADDR` | `:1143` | IMAP with STARTTLS (public port 143). `"off"` disables it. |
| `listen.smtps` | `BRIDGE_SMTPS_ADDR` | `:1465` | SMTP over TLS (public port 465). |
| `listen.smtp` | `BRIDGE_SMTP_ADDR` | `:1587` | SMTP with STARTTLS (public port 587). |
| `listen.health` | `BRIDGE_HEALTH_ADDR` | `:8080` | `/healthz` and the webhook (published on `127.0.0.1:18080`). |
| **`[debug]`** | | | |
| `debug.imap_trace` | `BRIDGE_IMAP_TRACE` | `false` | Logs all IMAP traffic, **including passwords and message contents**. For debugging only; never leave on. |

Environment-only settings:

| Variable | Default | What it does |
|---|---|---|
| `BRIDGE_CONFIG` | `/config/bridge.toml` | Where the settings file is (else `bridge.toml` in the data directory). |
| `BRIDGE_DATA_DIR` | `/data` | Where the bridge keeps its local copy of your mail. |
| `BRIDGE_ACCOUNTS_FILE` | `/data/accounts.txt` | Extra addresses added with `bridge accounts add`. |

Variables read by `docker-compose.yml` itself (put them in `.env`):

| Variable | Default | What it does |
|---|---|---|
| `BIND_ADDR` | `0.0.0.0` | Which address the mail ports listen on. `127.0.0.1` = this computer only. |
| `ACME_HTTP_BIND` | `80` | Host side of the certificate-challenge port. `127.0.0.1:1080` when another web server owns port 80. |
| `WEBHOOK_HTTPS_BIND` | `127.0.0.1:1443` | Host side of the webhook HTTPS port. `443` to publish it. |
| `HEALTH_BIND` | `127.0.0.1:18080` | Host address for the health and webhook port. Change it if something else already uses 18080; a web server forwarding the webhook (docs/webhook.md) must point at the same address. |
| `BRIDGE_CONFIG_FILE` | `./bridge.toml` | Which file to mount as the settings file. |

## Commands

Run them with `docker compose exec bridge bridge ...`. `accounts add/remove` edit the extra accounts file; an address listed in `bridge.toml` must be removed there.:

| Command | |
|---|---|
| `bridge config show` | The settings in effect and where each came from. |
| `bridge config init [path]` | Write a commented example `bridge.toml`. |
| `bridge accounts list` | The addresses being served. |
| `bridge accounts add you@example.com` | Serve another address (no restart). |
| `bridge accounts remove you@example.com` | Stop serving it; its local copy is deleted after `removal_grace`. |
| `bridge webhook` | Step-by-step webhook setup with your host name filled in. |

## Health check

`docker compose exec bridge wget -qO- http://127.0.0.1:8080/healthz` returns JSON such as

```json
{"status":"ok","version":"v0.1.0","mailflare":"reachable","accounts":2,
 "webhook":{"configured":true,"deliveries":12,"rejectedSignatures":0,"sendFailures":0}}
```

`status` is `ok` when the bridge can reach your Mailflare. If it cannot, `status` is `"degraded"`, `mailflare`
holds the reason (for example a DNS lookup failure, which usually means a typo in `mailflare_url`), and the HTTP
status is 503. `accounts` is the number of addresses being served.
