# No local Go toolchain needed: everything runs in Docker.
#
# The source is streamed into the container with tar instead of bind-mounted: Colima
# (and other VM-based Docker setups) only share $HOME, so a mount of a checkout
# elsewhere shows up empty. Nothing is written back into the checkout.
# Debian-based so gcc is present: gluon needs cgo (mattn/go-sqlite3).
GO_IMAGE ?= golang:1.26
GO_CACHE  = -v mailflare-imap-bridge-gocache:/root/.cache -v mailflare-imap-bridge-gomod:/go/pkg/mod
# COPYFILE_DISABLE / --no-xattrs: keep macOS metadata out of the stream (GNU tar warns about it).
SRC       = git ls-files -co --exclude-standard | COPYFILE_DISABLE=1 tar --no-xattrs -cf - -T -
# $(call in_go,<docker run flags>,<shell command run in /src>)
in_go     = $(SRC) | docker run --rm -i $(1) $(GO_CACHE) $(GO_IMAGE) sh -c 'mkdir /src && cd /src && tar -xf - && $(2)'

# Probe flags, e.g. make probe ARGS="-list -download-all" or ARGS="-watch 5m".
ARGS ?=
RECORD_DIR ?= recordings

.PHONY: test vet fmt build up down logs health probe probe-record clients clients-real acme-test stress fuzz

test:
	$(call in_go,,go vet ./... && go test -race ./...)

vet:
	$(call in_go,,go vet ./...)

# Repeated, shuffled runs of the sync and SMTP packages, to shake out flaky tests (~10 min).
stress:
	$(call in_go,,go test -race -shuffle=on -count=20 -timeout=50m ./internal/imapgw/... ./internal/smtpgw/...)

# Fuzz each bridge-owned parser for FUZZTIME (default 1m).
FUZZTIME ?= 1m
fuzz:
	$(call in_go,,for t in "FuzzPrepare ./internal/smtpgw" "FuzzSalvageState ./internal/imapgw" "FuzzWebhook ./internal/webhook" "FuzzResponseDecode ./internal/jmap" "FuzzSessionURLs ./internal/jmap"; do set -- $$t; go test -run=^$$ -fuzz="^$$1\$$" -fuzztime=$(FUZZTIME) $$2 || exit 1; done)

# Lists files gofmt would change and fails if there are any (run gofmt locally to fix).
fmt:
	$(call in_go,,test -z "$$(gofmt -l . | tee /dev/stderr)")

build:
	docker compose build

up:
	docker compose up -d

down:
	docker compose down

logs:
	docker compose logs -f --tail=100

health:
	docker compose exec -T bridge wget -qO- http://127.0.0.1:8080/healthz && echo

# Talk to your Mailflare with the app password from .env and print what the bridge would see.
probe:
	$(call in_go,--env-file .env,go run ./cmd/jmapprobe $(ARGS))

# Same, also saving scrubbed JMAP transcripts to $(RECORD_DIR) (fixtures for the fake
# server). Refuses to overwrite: move or delete an old $(RECORD_DIR) yourself first.
probe-record:
	@test ! -e "$(RECORD_DIR)" || { echo "$(RECORD_DIR) already exists; move or delete it first" >&2; exit 1; }
	@name=jmapprobe-record-$$$$; \
	  $(SRC) | docker run -i --name $$name --env-file .env $(GO_CACHE) $(GO_IMAGE) \
	    sh -c 'mkdir /src && cd /src && tar -xf - && go run ./cmd/jmapprobe -record /out $(ARGS)'; \
	  st=$$?; \
	  if docker container inspect $$name >/dev/null 2>&1; then \
	    mkdir -p "$(RECORD_DIR)" && docker cp $$name:/out/. "$(RECORD_DIR)"; \
	    docker container rm $$name >/dev/null; \
	  fi; exit $$st

clients:
	$(call in_go,,sh testclients/run.sh)

# Real Mailflare (reads MAILFLARE_* from .env); writes to the mailbox, sends one mail to itself.
clients-real:
	$(call in_go,--env-file .env,sh testclients/real.sh)

# HTTP-01 against Pebble (Let's Encrypt's test CA) in a throwaway container. Not yet run.
acme-test:
	$(call in_go,,sh testclients/acme-pebble.sh)
