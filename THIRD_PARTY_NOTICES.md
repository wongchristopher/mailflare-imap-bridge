# Third-party notices

mailflare-imap-bridge is MIT licensed (see [LICENSE](LICENSE)). It is built with the open-source Go modules listed
in `go.mod` and `go.sum`, each under its own license. The main ones that end up in the program and the Docker image:

| Module | License |
|---|---|
| [ProtonMail/gluon](https://github.com/ProtonMail/gluon) (IMAP engine) | MIT |
| [emersion/go-smtp](https://github.com/emersion/go-smtp), [go-message](https://github.com/emersion/go-message), [go-sasl](https://github.com/emersion/go-sasl), [go-imap](https://github.com/emersion/go-imap) | MIT |
| [caddyserver/certmagic](https://github.com/caddyserver/certmagic), [mholt/acmez](https://github.com/mholt/acmez) (Let's Encrypt) | Apache-2.0 |
| [mattn/go-sqlite3](https://github.com/mattn/go-sqlite3) | MIT |
| [BurntSushi/toml](https://github.com/BurntSushi/toml) | MIT |
| [sirupsen/logrus](https://github.com/sirupsen/logrus), [uber-go/zap](https://github.com/uber-go/zap) | MIT |
| [miekg/dns](https://github.com/miekg/dns), [golang.org/x/...](https://pkg.go.dev/golang.org/x), [google/uuid](https://github.com/google/uuid), [pierrec/lz4](https://github.com/pierrec/lz4) | BSD-style |
| [klauspost/cpuid](https://github.com/klauspost/cpuid), [bradenaw/juniper](https://github.com/bradenaw/juniper), [libdns/libdns](https://github.com/libdns/libdns) | MIT |
| [zeebo/blake3](https://github.com/zeebo/blake3) | CC0 / public domain |

The Docker image also contains Alpine Linux and its packages (ca-certificates, tzdata), under their own licenses.

The exact versions and the full license texts are in each module's source (`go mod download`, then look in the
module cache) and at the links above. This project contains no code from, and does not link to, Mailflare. It only
talks to a Mailflare installation over its public JMAP HTTP API.
