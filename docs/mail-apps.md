# Setting up your mail app

Every mail app needs the same five facts. Replace `imap.example.com` with the name you gave the bridge
(or `127.0.0.1` if you run it on your own computer; prefer that to the word `localhost`, which some apps resolve to an IPv6
address that Docker on a Mac does not serve).

| | Value |
|---|---|
| **Account type** | IMAP (not POP, not Exchange) |
| **Incoming server** | `imap.example.com`, port **993**, SSL/TLS (also called "IMAPS") |
| **Outgoing server** | `imap.example.com`, port **465** with SSL/TLS, or port **587** with STARTTLS |
| **User name** | your **full email address**, for both incoming and outgoing |
| **Password** | a **Mailflare app password**, for both incoming and outgoing. Not your Mailflare login password. |

Authentication method is "normal password" (sometimes shown as "PLAIN" or "LOGIN"). That is safe here because the
connection is encrypted with TLS first.

Make one app password in Mailflare under **Settings → App passwords**. It can cover several mailboxes. Each mail
address you use must also be listed under `accounts` in the bridge's `bridge.toml`.

> The bridge has been tested with the open-source clients isync/mbsync, msmtp and swaks. The graphical apps below
> all use standard IMAP and SMTP, so the settings are the same, but if one behaves oddly please
> [open an issue](https://github.com/wongchristopher/mailflare-imap-bridge/issues) and say which app and version.

## Apple Mail (Mac)

1. **Mail → Add Account… → Other Mail Account…**
2. Enter your name, your email address and the **app password**, then **Sign In**.
3. When it cannot find the server automatically, it asks for the servers: put `imap.example.com` in both the
   incoming and outgoing fields, and keep the user name as your full address.
4. Choose which things to sync (Mail only) and click **Done**.

Apple Mail guesses the SMTP port. If sending fails, open **Mail → Settings → Accounts → Server Settings →
Outgoing Mail Account → Edit SMTP Server List…** and set the port to 465 (SSL on) or 587.

## iPhone and iPad (iOS Mail)

1. **Settings → Mail → Accounts → Add Account → Other → Add Mail Account.**
2. Enter your name, address and the app password. Tap **Next**.
3. Choose **IMAP**. Fill in both server sections with `imap.example.com`, the full address as user name, and the
   app password.
4. Tap **Next**, leave Mail switched on, **Save**.

The bridge needs a certificate your phone trusts. A Let's Encrypt certificate (from `acme_domain`) is trusted
automatically. A certificate you made yourself is not, so on a phone use the public-server setup.

## Thunderbird

1. **Account Settings → Account Actions → Add Mail Account…**
2. Enter your name, address and the app password, then **Configure manually**.
3. Incoming: **IMAP**, `imap.example.com`, port **993**, **SSL/TLS**, authentication **Normal password**.
   Outgoing: `imap.example.com`, port **465**, **SSL/TLS**, **Normal password**.
4. User name: your full address, for both. **Done.**

## Outlook

Use **File → Add Account → Advanced options → Let me set up my account manually → IMAP** and fill in the values
from the table. The new Outlook for Windows and Outlook on the web do not support custom IMAP servers well;
Outlook 2016 and later classic versions do.

## Other apps

| App | Notes |
|---|---|
| **Android (Gmail app, K-9 / Thunderbird for Android, FairEmail)** | Choose "Other" or "IMAP"; use the table. |
| **mbsync (isync) / offlineimap / getmail** | Host `imap.example.com`, port 993, `TLSType IMAPS`, user your address, password the app password. |
| **msmtp / swaks / any SMTP client** | `imap.example.com` port 465 with TLS on, or port 587 with STARTTLS, auth LOGIN or PLAIN. |
| **aerc, mutt, neomutt** | Standard IMAP and SMTP settings from the table. |

## Things you will notice

- **Folders are flat.** Mailflare has no nested folders. A folder of yours whose name collides with a built-in one
  (Inbox, Sent, Drafts, Archive, Junk, Trash) is shown as `u.<name>`.
- **Imported mail can have `INBOX.` in folder names**, if your old mail server used that style. They are real
  folders in Mailflare; the bridge shows them as they are.
- **The Sent folder** gets your app's own copy of what you send, attachments included. If your app does not save
  its own copy, the bridge shows the message after a few minutes.
- **A new account fills in gradually** while the bridge makes its first copy of a big mailbox (about 10 messages a
  second). The first folder listing waits up to 20 seconds for the first sync so apps do not see an empty account.
- **Only "read" and "starred" are kept** as flags; other flags stay in your app.
