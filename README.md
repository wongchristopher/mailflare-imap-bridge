# mailflare-imap-bridge

**Use your [Mailflare](https://github.com/hieunc229/mailflare) mailbox in Apple Mail, iOS Mail, Thunderbird, Outlook
and any other mail app.**

Mailflare is mail on Cloudflare Workers. It has a web app, but ordinary mail apps speak IMAP and SMTP, which
Mailflare does not. This bridge sits in between: your mail apps talk IMAP/SMTP to the bridge, and the bridge talks
to Mailflare for you. ([Why is a bridge needed?](#why-is-a-bridge-needed))

<p align="center"><img src="docs/overview.png" width="440" alt="Your mail apps connect to the bridge with IMAP and SMTP over TLS; the bridge talks to Mailflare over HTTPS and JMAP; an optional webhook tells the bridge about new mail"></p>

*Your mail apps talk ordinary IMAP and SMTP to the bridge. The bridge talks to Mailflare over HTTPS. If you turn on the
[webhook](docs/webhook.md), Mailflare also tells the bridge the moment new mail arrives.*

> **Unofficial.** This is a community project. It is not made, endorsed or supported by the Mailflare project.

- **Small.** About 20 to 50 MB of memory once synced (more while a large mailbox is first copied; see [Sizing](docs/deployment.md#sizing)) and almost no CPU. A cheap VPS or a Raspberry Pi is plenty.
- **Private.** The bridge never stores your Mailflare password. Mail apps sign in with a Mailflare *app password*
  that the bridge only checks against Mailflare and keeps in memory.
- **Fast.** Optionally, Mailflare tells the bridge when mail arrives, so it shows up in your app within a second.
- **Free software**, MIT licensed.

---

## Why is a bridge needed?

Mail apps like Apple Mail and Thunderbird read mail over **IMAP**, a protocol where the app opens a long-lived TCP
connection to a mail server (usually on port 993) and keeps it open. They send mail over **SMTP** the same way.

Mailflare runs on Cloudflare Workers, and a Worker cannot be that kind of server:

- **Workers answer HTTP requests.** They also handle WebSockets, scheduled jobs and incoming mail from Cloudflare
  Email Routing. They cannot listen on an arbitrary TCP port such as 993, 143, 465 or 587.
- **Cloudflare's normal proxy only carries web traffic.** That is why the bridge's DNS record must be "DNS only".
- **IMAP is stateful.** The server keeps track of folders, message numbers and flags for every connected app. A
  Worker is stateless and short-lived, so that does not map onto it directly.

So Mailflare offers your mail over HTTPS (a JMAP-style API) for its web app. The bridge is a small program that does
speak IMAP and SMTP. It keeps a local copy of your mailbox so mail apps stay fast, and it translates to and from
Mailflare's API.

---

## What you need

| You need | Notes |
|---|---|
| A working Mailflare | You can sign in to its web page. You need its address, such as `https://mail.example.com`. |
| A Mailflare app password | Made in Mailflare: **Settings → App passwords**. See step 1 below. |
| A computer to run the bridge | A VPS, a home server, a Raspberry Pi, or just your own computer. It needs **Docker** with **Docker Compose 2.24 or newer** (`docker compose version`). |
| *For a server on the internet:* a domain name | For example `imap.example.com`, where you can add a DNS record. |

Pick the guide that matches how you want to use it:

- **[A. On a server on the internet](#a-quick-start-on-a-server-on-the-internet)**: your mail apps on your phone and
  laptop can all reach it from anywhere. Recommended.
- **[B. Just on this computer](#b-quick-start-just-on-this-computer)**: the quickest way to try it out.

---

## A. Quick start: on a server on the internet

You will do: make an app password, point a DNS name at the server, put three settings in a file, start it.
It takes about ten minutes.

### 1. Make a Mailflare app password

In Mailflare, open **Settings → App passwords** and create one. Choose the mailbox (or mailboxes) it should work for
and allow JMAP access. Mailflare shows the password **once**: copy it somewhere safe for step 6. Spaces in it are
ignored. One app password can cover several of your mailboxes, or you can make one for each.

(If you ever change your Mailflare password or two-factor setup, Mailflare deletes all app passwords; make new ones.)

### 2. Point a DNS name at your server

Pick a name for the bridge, such as `imap.example.com`, and add an **A record** for it pointing to your server's
public IP address. If your DNS is on Cloudflare, set the record to **DNS only** (grey cloud). Cloudflare's proxy
cannot carry mail traffic.

### 3. Open the ports

On the server's firewall (and in your cloud provider's firewall, if it has one), allow incoming TCP on:

| Port | What for |
|---|---|
| **80** | Getting your free certificate from Let's Encrypt (and renewing it) |
| **993** | Mail apps reading mail (IMAP over TLS) |
| **465** and **587** | Mail apps sending mail (SMTP) |
| 143 | Optional: IMAP with STARTTLS, which some apps try first |

Already running a web server on port 80? See [docs/deployment.md](docs/deployment.md#a-web-server-already-uses-port-80).

### 4. Get the files

On the server, in a new folder:

```sh
mkdir mailflare-imap-bridge && cd mailflare-imap-bridge
curl -fsSLO https://raw.githubusercontent.com/wongchristopher/mailflare-imap-bridge/main/docker-compose.yml
curl -fsSL  https://raw.githubusercontent.com/wongchristopher/mailflare-imap-bridge/main/bridge.example.toml -o bridge.toml
```

### 5. Fill in `bridge.toml`

Open it (`nano bridge.toml`) and set these three things. This is a complete example:

```toml
# 1. Your Mailflare address.
mailflare_url = "https://mail.example.com"

# 2. The mail addresses you want in your mail apps.
accounts = ["you@example.com", "you@example.org"]

[tls]
# 3. Your bridge's name from step 2, and a yes to Let's Encrypt's terms.
acme_domain    = "imap.example.com"
acme_agree_tos = true
```

### 6. Start it

```sh
docker compose up -d
docker compose logs -f
```

In the log you should see, within a few seconds, lines like:

```
TLS certificate comes from ACME (HTTP-01)
serving account   account=you@example.com
```

The bridge asks Let's Encrypt for the certificate as soon as it starts; this usually takes under two minutes. Check it:

```sh
docker compose exec bridge wget -qO- http://127.0.0.1:8080/healthz
# {"accounts":1,"mailflare":"reachable","status":"ok",...}
```

If something is off, see [Troubleshooting](docs/troubleshooting.md).

### 7. Add the account to your mail app

| Setting | Value |
|---|---|
| Incoming mail server (IMAP) | `imap.example.com`, port **993**, SSL/TLS |
| Outgoing mail server (SMTP) | `imap.example.com`, port **465**, SSL/TLS (or **587** with STARTTLS) |
| User name | your **full email address**, such as `you@example.com` |
| Password | the **Mailflare app password** from step 1 (not your Mailflare login password) |

Apple Mail, iOS, Thunderbird, Outlook and others: see [docs/mail-apps.md](docs/mail-apps.md).

**The first time a big mailbox is opened, the bridge copies it from Mailflare**, about 10 messages a second. A
mailbox of 8,000 messages takes around 15 minutes; your app fills in as it goes. After that, new mail arrives within
a minute, or within a second if you turn on the [webhook](docs/webhook.md).

### 8. Recommended: turn on the webhook (about 10 minutes)

It is optional, and everything above works without it. But with it, **new mail appears in your app within about a
second** instead of up to 20 seconds later, mail you send from Mailflare's web page shows up in Sent at once, and
failed sends are reported. Step-by-step instructions with copy-and-paste settings: **[docs/webhook.md](docs/webhook.md)**.

---

## B. Quick start: just on this computer

Same idea, but nothing is exposed to the internet and no domain name is needed. Mail apps on this computer connect
to `127.0.0.1`. You need your own certificate, which takes one command.

```sh
mkdir mailflare-imap-bridge && cd mailflare-imap-bridge
curl -fsSLO https://raw.githubusercontent.com/wongchristopher/mailflare-imap-bridge/main/docker-compose.yml
curl -fsSL  https://raw.githubusercontent.com/wongchristopher/mailflare-imap-bridge/main/bridge.example.toml -o bridge.toml

# a certificate for "localhost", valid for about two years (uses Docker, nothing to install)
mkdir tls
docker run --rm --user "$(id -u):$(id -g)" -v "$PWD/tls:/out" alpine/openssl req -x509 \
  -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 825 -subj "/CN=localhost" \
  -addext "subjectAltName=DNS:localhost,IP:127.0.0.1" -keyout /out/privkey.pem -out /out/fullchain.pem
chmod 644 tls/fullchain.pem   # the certificate is public; the private key stays 600 (owner only)
# Linux only: the container runs as user 10001, so hand it the key. On macOS and Windows (Docker Desktop, Colima)
# the key is already readable inside the container and you can skip this line.
sudo chown 10001:10001 tls/privkey.pem

# keep the bridge reachable from this computer only
printf 'BIND_ADDR=127.0.0.1\nACME_HTTP_BIND=127.0.0.1:1080\n' > .env
```

Edit `bridge.toml`: set `mailflare_url` and `accounts` (leave the `[tls]` options commented out), then:

```sh
docker compose up -d
docker compose exec bridge wget -qO- http://127.0.0.1:8080/healthz
```

> **Mac with Colima?** Colima only shares your home folder with Docker, so do this in a folder under your home
> directory (for example `~/mailflare-imap-bridge`), not on an external volume. Docker Desktop has no such limit.

Your mail app will not trust a certificate you made yourself, so tell your computer to trust it once:

- **macOS:** `sudo security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain tls/fullchain.pem`
- **Windows** (as administrator): `certutil -addstore -f Root tls\fullchain.pem`
- **Linux:** copy it to `/usr/local/share/ca-certificates/mailflare-bridge.crt` and run `sudo update-ca-certificates`.
  (Thunderbird keeps its own list: accept the certificate when it asks.)

Then add the account with server **`127.0.0.1`** (type the numbers, not the word `localhost`), ports 993 and 465, as in
the table above. On a Mac, `localhost` can fail in Mail because it tries the IPv6 address first and does not retry the
IPv4 one; `127.0.0.1` always works, and the certificate above covers it.

---

## Everyday use

| I want to... | Do this (in the folder with `docker-compose.yml`) |
|---|---|
| See the log | `docker compose logs -f` |
| Add or remove a mail address | Edit `accounts` in `bridge.toml`. It applies within seconds, no restart. Removing an address deletes only the bridge's local copy after 2 minutes; your mail in Mailflare is never touched. |
| Change another setting | Edit `bridge.toml`, then `docker compose restart` |
| See every setting and where it came from | `docker compose exec bridge bridge config show` |
| Update to the newest version | `docker compose pull && docker compose up -d` |
| Stop it | `docker compose down` (your local copy is kept) |
| Start completely fresh | `docker compose down -v` (deletes the local copy; mail apps resync from Mailflare) |
| Get new mail within a second | Turn on the [webhook](docs/webhook.md) (recommended) |

## What works, and what does not

**Works:** reading mail, folders (create, rename, delete), moving and deleting messages, read and starred flags,
drafts, sending (with attachments, Cc and Bcc), the Sent folder, search in your mail app, several mail addresses at
once, push-style updates in apps that use IMAP IDLE.

**Limits, because of how Mailflare works:**

- Mailflare has no nested folders, so your mail app shows a flat list. A folder that has the same name as a built-in
  one (for example your own folder called "Trash") appears as `u.Trash`.
- Only the read and starred flags are kept; other flags (like "answered" or colored flags) stay in your app only.
- A message lives in exactly one folder, so IMAP `COPY` into a folder is done as a move. Apps that move mail with
  `COPY` + delete (many do) work; an app that really wants to keep a copy in both places ends up with a move. `COPY` into
  Sent or Drafts is refused.
- You can only save drafts into Drafts. Apps that "archive by copying to a local folder" will fail to upload.
- Changes you make in Mailflare's web page reach your apps within a minute (or the poll interval you set).
- A From address that is not the account's own address is refused when sending.

## More documentation

| | |
|---|---|
| [Mail app settings](docs/mail-apps.md) | Apple Mail, iOS, Thunderbird, Outlook, and what the settings mean |
| [Deployment](docs/deployment.md) | DNS, firewall, certificates, running behind Caddy or nginx, backups, `docker run` without Compose |
| [Configuration](docs/configuration.md) | Every setting, its environment variable, and its default |
| [Webhook](docs/webhook.md) | **Recommended:** mail within a second of arriving, step by step |
| [Troubleshooting](docs/troubleshooting.md) | "It does not connect", "login failed", "folder is empty", and more |
| [How it works](docs/how-it-works.md) | Design, security model, and what the bridge asks of Mailflare |

## Contributing, security, license

- Bugs and ideas: please open an issue. To work on the code, see [CONTRIBUTING.md](CONTRIBUTING.md); you only need
  Docker, no Go toolchain.
- To report a security problem privately, see [SECURITY.md](SECURITY.md).
- MIT licensed: see [LICENSE](LICENSE). Third-party licenses: [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
- "Mailflare" is the name of another project; this one only works with it and is not affiliated with it.
