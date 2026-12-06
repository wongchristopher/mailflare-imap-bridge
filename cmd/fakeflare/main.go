// fakeflare serves the in-memory fake Mailflare used by the tests, so real mail
// clients can be pointed at a bridge without touching a real mailbox
// (see testclients/run.sh). Never use it for anything else.
package main

import (
	"encoding/pem"
	"fmt"
	"os"
	"os/signal"

	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: fakeflare <address> <ca-out.pem>")
		os.Exit(2)
	}
	addr := os.Args[1]
	f := mailflaretest.New("app-password", "Test <"+addr+">", "Pat <pat@example.test>")
	defer f.Close()
	f.AddFolder("u-proj", "Projects", "1")
	for i := range 5 {
		f.Deliver("1-inbox", fmt.Appendf(nil, "From: Pat <pat@example.test>\r\nTo: %s\r\nSubject: Seeded message %d\r\nMessage-ID: <seed%d@example.test>\r\nDate: Mon, 1 Jun 2026 10:0%d:00 +0000\r\n\r\nHello number %d\r\n", addr, i, i, i, i))
	}
	cert := f.Certificate()
	if err := os.WriteFile(os.Args[2], pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(f.URL)
	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt)
	<-c
}
