#!/bin/sh
# NOT YET RUN. Runs the HTTP-01 flow end to end against Pebble (Let's Encrypt's ACME test
# server, version pinned below) inside a throwaway container. No credentials involved.
# It downloads and runs third-party code, so read it first. Run: make acme-test
set -eu
PEBBLE_VERSION=v2.10.0
export GOFLAGS=-mod=mod
cd /tmp && mkdir -p pb && cd pb && go mod init pb >/dev/null 2>&1
go get github.com/letsencrypt/pebble/v2@$PEBBLE_VERSION >/dev/null 2>&1
export PEBBLE_DIR=$(go list -m -f '{{.Dir}}' github.com/letsencrypt/pebble/v2)
go build -o /tmp/pebble github.com/letsencrypt/pebble/v2/cmd/pebble
echo "127.0.0.1 mail.acme-test.example" >> /etc/hosts
cat > /tmp/pebble.json <<JSON
{"pebble":{"listenAddress":"0.0.0.0:14000","managementListenAddress":"0.0.0.0:15000",
"certificate":"$PEBBLE_DIR/test/certs/localhost/cert.pem","privateKey":"$PEBBLE_DIR/test/certs/localhost/key.pem",
"httpPort":5002,"tlsPort":5001,"ocspResponderURL":"","externalAccountBindingRequired":false}}
JSON
PEBBLE_VA_NOSLEEP=1 /tmp/pebble -config /tmp/pebble.json >/tmp/pebble.log 2>&1 &
sleep 2
cd /src
export PEBBLE_DOMAIN=mail.acme-test.example GOFLAGS=
go test -count=1 -v -run TestIssueWithPebble ./internal/acmecert 2>&1 | grep -v '^{' | tail -15
