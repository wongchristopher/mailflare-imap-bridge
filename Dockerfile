# syntax=docker/dockerfile:1

# ---- build ----
FROM golang:1.26-alpine AS build
# The IMAP engine (gluon) stores mail in SQLite through cgo, so a C toolchain is needed.
ARG VERSION=dev
RUN apk add --no-cache build-base git
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=1 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/bridge ./cmd/bridge \
 && CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /out/jmapprobe ./cmd/jmapprobe

# ---- run ----
FROM alpine:3.22
RUN apk add --no-cache ca-certificates tzdata \
 && adduser -D -H -u 10001 bridge \
 && mkdir -p /data /tls && chown bridge:bridge /data
COPY --from=build /out/ /usr/local/bin/
USER bridge
VOLUME ["/data"]
# Unprivileged ports inside the container; docker-compose.yml maps 993, 143, 465 and 587 onto them.
EXPOSE 1993 1143 1465 1587 1080 8080
HEALTHCHECK --interval=30s --timeout=6s --start-period=15s \
  CMD wget -qO- http://127.0.0.1:8080/healthz >/dev/null || exit 1
LABEL org.opencontainers.image.title="mailflare-imap-bridge" \
      org.opencontainers.image.description="IMAP and SMTP front end for Mailflare, so ordinary mail apps can use a Mailflare mailbox" \
      org.opencontainers.image.licenses="MIT"
ENTRYPOINT ["bridge"]
