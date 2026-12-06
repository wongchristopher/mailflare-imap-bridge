package main

import (
	"fmt"
	"io"
	"net/url"

	"mailflare-imap-bridge/internal/config"
	"mailflare-imap-bridge/internal/webhook"
)

// webhookCmd prints how to connect Mailflare's new-mail webhook, and what is still missing.
func webhookCmd(out io.Writer) int {
	cfg, err := config.FromEnv()
	if err != nil {
		fmt.Fprintln(out, "config:", err)
		return 2
	}
	host := cfg.PublicHost
	secretSet := cfg.WebhookSecret != ""
	hookURL := "https://<your-host>" + webhook.Path
	if host != "" {
		hookURL = (&url.URL{Scheme: "https", Host: host, Path: webhook.Path}).String()
	}

	fmt.Fprintln(out, "Mailflare can tell the bridge the moment mail arrives, so mail apps see it within about a second")
	fmt.Fprintln(out, "instead of waiting for the next poll. It is optional: without it the bridge polls every 20 s.")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "1. In Mailflare (as the primary admin): Webhooks -> add a webhook")
	fmt.Fprintf(out, "     URL:     %s\n", hookURL)
	fmt.Fprintln(out, "     Events:  message.inbound (new mail) and message.outbound (mail sent from Mailflare's web UI or API")
	fmt.Fprintln(out, "              shows in Sent at once) and message.failed (a send Mailflare accepted but couldn't deliver:")
	fmt.Fprintln(out, "              logged as a warning and counted in /healthz as sendFailures)")
	fmt.Fprintln(out, "   Mailflare shows the signing secret (whsec_...) once. Copy it.")
	fmt.Fprintln(out, "2. Put it in bridge.toml ([webhook] secret = \"whsec_...\") or .env (BRIDGE_WEBHOOK_SECRET=whsec_...) and restart.")
	fmt.Fprintln(out, "3. Make the URL reach the bridge. Mailflare only calls public https:// addresses with a host name:")
	if cfg.WebhookHTTPSAddr != "" {
		fmt.Fprintf(out, "     The bridge serves it itself on %s with its own certificate: publish that as port 443\n", cfg.WebhookHTTPSAddr)
		fmt.Fprintln(out, "     (WEBHOOK_HTTPS_BIND=443 in .env for docker compose).")
	} else {
		fmt.Fprintln(out, "     a) no other web server on 443: set BRIDGE_WEBHOOK_HTTPS_ADDR=:1443 and WEBHOOK_HTTPS_BIND=443")
		fmt.Fprintln(out, "        (the bridge uses its own certificate for the URL above), or")
		fmt.Fprintln(out, "     b) behind Caddy: reverse_proxy only the hook path to the bridge's health port, e.g.")
		fmt.Fprintf(out, "          handle %s { reverse_proxy 127.0.0.1:18080 }\n", webhook.Path)
	}
	fmt.Fprintln(out, "4. Use Mailflare's \"test\" button on the webhook: the bridge log shows \"webhook received\" and")
	fmt.Fprintln(out, "   /healthz shows the delivery count.")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "This bridge:")
	check := func(ok bool, yes, no string) {
		if ok {
			fmt.Fprintln(out, "  [x]", yes)
		} else {
			fmt.Fprintln(out, "  [ ]", no)
		}
	}
	check(secretSet, "BRIDGE_WEBHOOK_SECRET is set (webhook is on, polling slowed to "+cfg.PollInterval.String()+")", "BRIDGE_WEBHOOK_SECRET is not set (webhook is off)")
	check(host != "", "public host name: "+host, "public host name unknown: set BRIDGE_PUBLIC_HOST (or BRIDGE_ACME_DOMAIN) to print the exact URL")
	return 0
}
