#!/bin/sh
# Runs inside a Debian golang container with the source in /src (see `make clients`).
# Starts the fake Mailflare and the bridge, then drives them with open-source clients:
# isync/mbsync (IMAP) and swaks + msmtp (SMTP submission).
set -eu
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq >/dev/null && apt-get install -y -qq isync msmtp swaks libnet-ssleay-perl libio-socket-ssl-perl openssl ca-certificates >/dev/null
cd /src
ADDR=alex@example.test
W=/work; mkdir -p $W/tls $W/data $W/mail; cd /src
go build -o $W/bridge ./cmd/bridge && go build -o $W/fakeflare ./cmd/fakeflare

$W/fakeflare $ADDR $W/fake-ca.pem > $W/url & sleep 1
URL=$(cat $W/url)
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 -subj /CN=localhost \
  -addext subjectAltName=DNS:localhost -keyout $W/tls/key.pem -out $W/tls/cert.pem 2>/dev/null
export BRIDGE_DATA_DIR=$W/data BRIDGE_TLS_CERT=$W/tls/cert.pem BRIDGE_TLS_KEY=$W/tls/key.pem
export MAILFLARE_URL=$URL SSL_CERT_FILE=$W/fake-ca.pem BRIDGE_HEALTH_ADDR=127.0.0.1:8080
$W/bridge accounts add $ADDR
BRIDGE_IMAP_TRACE=1 $W/bridge >$W/bridge.log 2>&1 & sleep 2

echo "== mbsync: first sync (IMAPS :1993, app password)"
cat > $W/mbsyncrc <<RC
IMAPAccount t
Host localhost
Port 1993
User $ADDR
Pass app-password
TLSType IMAPS
CertificateFile $W/tls/cert.pem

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
Sync All
Expunge Both
SyncState *
RC
mbsync -c $W/mbsyncrc -a || { tail -20 $W/bridge.log; exit 1; }
echo "mbsync exit: $?"; grep -v "^{" $W/bridge.log | cut -c1-200 | tail -40; echo "-- folders:"; ls $W/mail
echo "-- INBOX messages: $(ls $W/mail/INBOX/new $W/mail/INBOX/cur | grep -vc "^\$\|:$")"
grep -rl "Seeded message 3" $W/mail/INBOX >/dev/null && echo "OK seeded message synced"

echo "== mbsync: read + flag + delete locally, push back, create folder"
cd $W/mail/INBOX; for m in new/*; do mv "$m" "cur/$(basename $m):2,"; done; cd cur
f=$(ls | head -1); mv "$f" "${f%%:*}:2,SF"          # seen + flagged
rm "$(ls | tail -1)"                                  # delete one
mkdir -p $W/mail/Receipts/cur $W/mail/Receipts/new $W/mail/Receipts/tmp
cd /; mbsync -c $W/mbsyncrc -a && echo "OK second sync accepted"
echo "-- INBOX after: $(ls $W/mail/INBOX/cur $W/mail/INBOX/new | grep -vc "^\$\|:$")"

echo "== mbsync over STARTTLS (:1143), and no password in the clear there"
mkdir -p $W/mail2
sed -e "s/Port 1993/Port 1143/" -e "s/TLSType IMAPS/TLSType STARTTLS/" -e "s#$W/mail/#$W/mail2/#g" $W/mbsyncrc > $W/mbsyncrc2
mbsync -c $W/mbsyncrc2 -a && grep -rl "Seeded message 3" $W/mail2/INBOX >/dev/null && echo "OK mbsync over STARTTLS"
perl -MIO::Socket::INET -e '
  my $s = IO::Socket::INET->new("localhost:1143") or die; my $g = <$s>;
  print $s "a1 LOGIN alex\@example.test app-password\r\n"; my $r = <$s>;
  print(($g =~ /LOGINDISABLED/ && $r =~ /^a1 NO/) ? "OK plaintext LOGIN refused: $r" : "FAIL plaintext LOGIN: $g $r"); exit($r =~ /^a1 NO/ ? 0 : 1)'

echo "== swaks: send over STARTTLS :1587 with AUTH PLAIN, attachment, Bcc"
printf 'attachment-bytes-1234' > $W/att.txt
swaks --server localhost:1587 --tls --auth PLAIN --auth-user $ADDR --auth-password app-password \
  --from $ADDR --to pat@example.test --bcc secret@example.test --header "Subject: swaks test" --body "hi from swaks" \
  --attach @$W/att.txt --protocol ESMTP 2>&1 | tail -12

echo "== swaks: wrong From header and wrong password"
swaks --server localhost:1465 --tls-on-connect --auth PLAIN --auth-user $ADDR --auth-password app-password \
  --from $ADDR --to pat@example.test --header "From: someone@else.test" 2>&1 | tail -6 || true
swaks --server localhost:1465 --tls-on-connect --auth LOGIN --auth-user $ADDR --auth-password nope \
  --from $ADDR --to pat@example.test 2>&1 | tail -6 || true

echo "== msmtp: send over implicit TLS :1465 with AUTH LOGIN"
cat > $W/msmtprc <<RC
account t
host localhost
port 1465
tls on
tls_starttls off
tls_trust_file $W/tls/cert.pem
auth login
user $ADDR
password app-password
from $ADDR
RC
printf 'From: %s\r\nTo: pat@example.test\r\nSubject: msmtp test\r\n\r\nhello from msmtp\r\n' $ADDR | msmtp -C $W/msmtprc --account=t pat@example.test && echo "OK msmtp sent"

echo "== mbsync again: the Sent folder after sends (no client APPEND happened)"
sleep 1; mbsync -c $W/mbsyncrc -a; echo "-- Sent: $(ls $W/mail/Sent/cur 2>/dev/null | wc -l) messages (rebuild hidden for 3 min; expect 0)"
echo "== bridge log (SMTP, errors):"; grep -E '"level":"ERROR"|accepted by Mailflare|smtp login rejected|refused' $W/bridge.log | cut -c1-220 | head -12 || true
echo "== done"
