# Contributing

Thanks for helping. Bug reports with the log lines and the mail app you use are the most valuable thing.

## Working on the code

You need **Docker** and `make`. No Go toolchain is required: the Makefile runs everything in a container.

```sh
make test      # go vet + go test -race on everything
make fmt       # fails and lists files if gofmt would change them
make clients   # drives the bridge with real IMAP/SMTP clients (isync, msmtp) against a fake Mailflare
```

`make clients-real` and `make probe` talk to a real Mailflare using the values in `.env` (copy `.env.example`).
They write to that mailbox; use a throwaway one.

Build the image: `docker build -t mailflare-imap-bridge:dev .`, then point `docker-compose.yml` at it
(or uncomment `build: .`).

## Pull requests

- Keep a change focused, with a test where it makes sense (`internal/mailflare/mailflaretest` is a fake Mailflare
  for end-to-end tests).
- Run `make test` and `make fmt` first.
- Do not include real mail addresses, host names, passwords or message contents in code, tests, logs or issues.
- By contributing you agree your work is released under the MIT license.
