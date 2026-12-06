# Turn on the webhook (optional, but recommended)

**Optional:** the bridge works fine without it.
**Recommended:** with it, new mail shows up in your mail app **within about a second** instead of up to 20 seconds
later, mail you send from Mailflare's own web page appears in your Sent folder at once, and failed sends are
reported in the log. It also lets the bridge ask Mailflare for changes only once a minute instead of every 20
seconds, which is gentler on your Cloudflare usage. It takes about 10 minutes, once.

## How it works, in one paragraph

A *webhook* is Mailflare calling a web address of yours whenever something happens. Here, that address is on your
bridge. Mailflare says "something changed" and the bridge immediately checks Mailflare for the real mail. The call
carries a secret signature so nobody else can trigger it, and the bridge never trusts or stores what is in it.

## Before you start

- The bridge already works (you can read mail in your app).
- You are the **primary admin** of your Mailflare (only the primary admin can create webhooks).
- You are on the machine that runs the bridge, in the folder with `docker-compose.yml`.

## Step 1: choose how Mailflare will reach the bridge

Mailflare can only call a public **`https://` address with a host name** (not an IP address, not `http`). Pick the
case that matches your server:

| Your situation | Choose |
|---|---|
| **Nothing else on this server uses port 443** (no Caddy, nginx, Apache...) | **Option A** (simplest) |
| **A web server already uses port 443** | **Option B** |
| The bridge runs on your own computer, not a public server | You cannot use the webhook. Skip it; polling works. |

### Option A: the bridge serves the webhook itself

1. Make sure port **443** is open in your firewall (like you did for 993 in the README).
2. In `bridge.toml`, add:

   ```toml
   [webhook]
   https_addr = ":1443"
   ```

3. In `.env` (create the file next to `docker-compose.yml` if it is not there), add the line:

   ```
   WEBHOOK_HTTPS_BIND=443
   ```

4. Your webhook address is: **`https://imap.example.com/hooks/mailflare`**, using the same name as `acme_domain`
   (the bridge uses the same certificate for it). Write it down for step 2.

Do not start the bridge yet; the secret from step 2 goes in first.

### Option B: your web server forwards it to the bridge

1. Pick a **second name** for the webhook, such as `imap-hook.example.com`, and add an **A record** for it to your
   server (DNS only if you use Cloudflare), just like you did for the bridge's own name. Use a different name from
   the bridge's: your web server will get its own certificate for this one.
2. Add this to your web server so that **only** the webhook path reaches the bridge.

   **Caddy** (Caddy gets the certificate for you):

   ```
   imap-hook.example.com {
       handle /hooks/mailflare {
           reverse_proxy 127.0.0.1:18080
       }
       respond 404
   }
   ```

   **nginx** (get a certificate for that name first, for example with certbot):

   ```
   server {
       listen 443 ssl;
       server_name imap-hook.example.com;
       # ssl_certificate and ssl_certificate_key for imap-hook.example.com go here
       location = /hooks/mailflare { proxy_pass http://127.0.0.1:18080; }
       location / { return 404; }
   }
   ```

   Reload the web server.
3. Your webhook address is: **`https://imap-hook.example.com/hooks/mailflare`**. Write it down for step 2.

## Step 2: create the webhook in Mailflare

1. Sign in to Mailflare's web page as the primary admin and open the **webhook settings** (look for *Webhooks* in
   Mailflare's settings).
2. Add a new webhook:
   - **URL:** the address from step 1.
   - **Events:** tick **all three**: `message.inbound`, `message.outbound` and `message.failed`.
3. Mailflare may ask you to confirm your identity again (a fresh security check). Do it.
4. Mailflare now shows a **signing secret** that starts with `whsec_`. **It is shown only once.** Copy it now.
   If you lose it, create the webhook again (or use Mailflare's rotate-secret option).

## Step 3: give the secret to the bridge

On the server, in the same folder, add this line to `.env` (replace the value with yours; keep it private):

```
BRIDGE_WEBHOOK_SECRET=whsec_paste_your_secret_here
```

Then restart the bridge so it picks it up:

```sh
docker compose up -d
```

## Step 4: test it

1. In Mailflare, press **Test** on the webhook.
2. On the server:

   ```sh
   docker compose logs --tail 20 bridge
   docker compose exec bridge wget -qO- http://127.0.0.1:8080/healthz
   ```

   You should see `webhook received` in the log, and in the health output `"webhook":{"configured":true,"deliveries":1,...}`.
3. Send yourself an email. It should appear in your mail app in a second or two.

**All three happened?** You are done. The bridge now polls once a minute as a safety net and reacts instantly to the
webhook. (If a call is ever lost, the next poll catches up, so nothing can be missed.)

## What the bridge does with each event

| Event | What the bridge does |
|---|---|
| `message.inbound` | Checks the mailbox the mail was addressed to. |
| `message.outbound` | Checks every mailbox (the event does not say who sent it), so mail sent from Mailflare's web page reaches your Sent folder at once. Mail sent through the bridge is unaffected. |
| `message.failed` | Logs a warning with Mailflare's error and counts it as `sendFailures` in `/healthz`. Your mail app cannot be told, because it already showed "sent". |

## If it does not work

| What you see | What it means |
|---|---|
| Mailflare's Test says the call failed or timed out | Mailflare cannot reach your address. From another computer, run `curl -i https://YOUR-ADDRESS/hooks/mailflare`: it should answer **405 Method Not Allowed** (that is correct; it only accepts POST). A timeout means port 443 or the DNS record is wrong; a certificate error means the name has no valid certificate. |
| The log says `webhook rejected: bad or missing signature`, or `rejectedSignatures` in `/healthz` goes up | The secret in `.env` is not the one Mailflare showed. Copy it again (or rotate it in Mailflare), fix `BRIDGE_WEBHOOK_SECRET`, then `docker compose up -d`. |
| `/healthz` shows `"configured": false` | `BRIDGE_WEBHOOK_SECRET` is missing or in the wrong file. It must be in `.env` next to `docker-compose.yml`. |
| The test works but new mail is still slow | Make sure `message.inbound` is ticked on the webhook. |
| Port 443 is already in use (Option A) | Another program owns it: use Option B. |

`docker compose exec bridge bridge webhook` prints these steps with your own host name filled in.

## Is it safe?

Yes. Every call must carry a valid HMAC-SHA256 signature made with your secret, or it is refused and ignored. Calls
are rate limited. The content of a call is never trusted, stored or logged: a valid call only makes the bridge
check Mailflare sooner. Only the single path `/hooks/mailflare` is exposed.
