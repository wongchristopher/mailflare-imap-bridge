#!/bin/sh
# Drives the bridge against a REAL Mailflare with isync and msmtp (see `make clients-real`).
# Needs MAILFLARE_URL, MAILFLARE_USER, MAILFLARE_APP_PASSWORD in the environment.
# Writes to the mailbox: toggles a flag, makes and removes a folder, sends ONE mail to
# the account's own address and deletes the copies afterwards.
set -eu
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq >/dev/null && apt-get install -y -qq isync msmtp openssl ca-certificates >/dev/null
W=/work; mkdir -p $W/tls $W/data $W/mail; cd /src
go build -o $W/bridge ./cmd/bridge
ADDR=$MAILFLARE_USER
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 -subj /CN=localhost \
  -addext subjectAltName=DNS:localhost -keyout $W/tls/key.pem -out $W/tls/cert.pem 2>/dev/null
export BRIDGE_DATA_DIR=$W/data BRIDGE_TLS_CERT=$W/tls/cert.pem BRIDGE_TLS_KEY=$W/tls/privkey.pem BRIDGE_TLS_KEY=$W/tls/key.pem BRIDGE_HEALTH_ADDR=127.0.0.1:8080
$W/bridge accounts add $ADDR >/dev/null
$W/bridge >$W/bridge.log 2>&1 &
sleep 2
cat > $W/mbsyncrc <<RC
IMAPAccount t
Host localhost
Port 1993
User $ADDR
PassCmd "printenv MAILFLARE_APP_PASSWORD"
TLSType IMAPS
CertificateFile $W/tls/cert.pem
Timeout 120

IMAPStore t-remote
Account t

MaildirStore t-local
Path $W/mail/
Inbox $W/mail/INBOX
SubFolders Verbatim

Channel t
Far :t-remote:
Near :t-local:
Patterns *
Create Both
Remove Both
Expunge Both
Sync All
SyncState *
RC
sync() { mbsync -c $W/mbsyncrc -a 2>&1 | grep -v "Maildir notice"; }
count() { ls $W/mail/$1/new $W/mail/$1/cur 2>/dev/null | grep -v '^$' | grep -vc ':$' || true; }
show() { for d in $W/mail/*/; do n=$(basename $d); echo "   $n: $(count $n)"; done; }

echo "== 1. first sync (timing it)"; start=$(date +%s); sync; echo "took $(( $(date +%s) - start )) s"; show
echo "== 2. create folder BridgeTest from the client"
mkdir -p $W/mail/BridgeTest/cur $W/mail/BridgeTest/new $W/mail/BridgeTest/tmp; sync
ls -d $W/mail/BridgeTest >/dev/null && echo "   BridgeTest present locally"
echo "== 3. send one mail to myself with msmtp (implicit TLS :1465)"
cat > $W/msmtprc <<RC
account t
host localhost
port 1465
tls on
tls_starttls off
tls_trust_file $W/tls/cert.pem
auth plain
user $ADDR
passwordeval printenv MAILFLARE_APP_PASSWORD
from $ADDR
RC
SUBJ="bridge-client-test $(date +%s)"
{ printf 'From: %s\r\nTo: %s\r\nSubject: %s\r\nMessage-ID: <%s@bridge.test>\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=XX\r\n\r\n--XX\r\nContent-Type: text/plain\r\n\r\nhello from msmtp via the bridge\r\n--XX\r\nContent-Type: text/plain; name=note.txt\r\nContent-Disposition: attachment; filename=note.txt\r\n\r\nATTACHMENT-MARKER-1234\r\n--XX--\r\n' "$ADDR" "$ADDR" "$SUBJ" "$(date +%s)"; } > $W/msg.eml
msmtp -C $W/msmtprc --account=t $ADDR < $W/msg.eml && echo "   msmtp: sent '$SUBJ'"

echo "== 4. wait for the delivered copy to reach INBOX (poll every 20 s, up to 3 min)"
found=""
for i in 1 2 3 4 5 6 7 8 9; do
  sleep 20; sync >/dev/null
  f=$(grep -rl "$SUBJ" $W/mail/INBOX 2>/dev/null | head -1 || true)
  if [ -n "$f" ]; then found=$f; echo "   arrived after ~$((i*20)) s"; break; fi
done
[ -n "$found" ] || echo "   NOT FOUND in INBOX"
[ -n "$found" ] && { grep -q ATTACHMENT-MARKER "$found" && echo "   delivered copy has the attachment" || echo "   delivered copy has NO attachment (Mailflare rebuild)"; }

echo "== 5. flag it from the client, push, then unflag"
if [ -n "$found" ]; then
  n=$(basename "$found"); d=$(dirname "$found"); base=${n%%:*}
  mv "$found" "$W/mail/INBOX/cur/$base:2,FS"; sync
  echo "   flagged+seen pushed"
  mv "$W/mail/INBOX/cur/$base:2,FS" "$W/mail/INBOX/cur/$base:2,S"; sync; echo "   unflagged pushed"
fi

echo "== 6. Sent folder: client sent but did not APPEND; hold is 3 min, then the bridge files the client's bytes"
for i in 1 2 3 4 5 6 7 8 9 10; do
  sleep 25; sync >/dev/null
  s=$(grep -rl "$SUBJ" $W/mail/Sent 2>/dev/null | head -1 || true)
  if [ -n "$s" ]; then echo "   in Sent after ~$((i*25)) s"; grep -q ATTACHMENT-MARKER "$s" && echo "   Sent copy has the attachment (client's own bytes)" || echo "   Sent copy has NO attachment"; break; fi
done
[ -n "${s:-}" ] || echo "   NOT in Sent yet"

echo "== 7. clean up: delete the test mails and the folder"
for f in $(grep -rl "$SUBJ" $W/mail/INBOX $W/mail/Sent 2>/dev/null || true); do rm "$f"; done
rm -rf $W/mail/BridgeTest
sync; show
echo "== bridge log: warnings and errors"
grep -E '"level":"(ERROR|WARN)"' $W/bridge.log | cut -c1-240 | head -15 || true
echo "== done"
