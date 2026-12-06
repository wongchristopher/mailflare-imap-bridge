package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestWebhookCmd(t *testing.T) {
	t.Setenv("MAILFLARE_URL", "https://mail.example.com")
	t.Setenv("BRIDGE_PUBLIC_HOST", "mail.example.org")
	t.Setenv("BRIDGE_WEBHOOK_SECRET", "")
	var out bytes.Buffer
	if code := webhookCmd(&out); code != 0 {
		t.Fatal(code)
	}
	s := out.String()
	for _, want := range []string{"https://mail.example.org/hooks/mailflare", "message.inbound", "[ ] BRIDGE_WEBHOOK_SECRET is not set", "[x] public host name: mail.example.org", "reverse_proxy"} {
		if !strings.Contains(s, want) {
			t.Errorf("output lacks %q:\n%s", want, s)
		}
	}
	t.Setenv("BRIDGE_WEBHOOK_SECRET", "whsec_x")
	out.Reset()
	webhookCmd(&out)
	if s := out.String(); !strings.Contains(s, "[x] BRIDGE_WEBHOOK_SECRET is set") || strings.Contains(s, "whsec_x") {
		t.Errorf("secret state wrong or secret printed:\n%s", s)
	}
}
