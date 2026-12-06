package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestScrubber(t *testing.T) {
	sc := newScrubber("mail.real.example")
	in := `{"methodResponses":[["Email/get",{"state":"c1:9","list":[
	  {"id":"e1","subject":"Secret plans","preview":"hello there","size":120,
	   "messageId":["abc@real.example"],"keywords":{"$seen":true},
	   "from":[{"name":"Alice Real","email":"Alice@Real.example"}]},
	  {"id":"e2","subject":"Re: Secret plans","inReplyTo":["abc@real.example"],
	   "to":[{"name":"Alice R.","email":"alice@real.example"}]}
	]},"g"]],"sessionState":"s","note":"see https://mail.real.example/jmap and bob@other.example",
	"mailbox":{"id":"m1","name":"Alice Real <alice@real.example>"}}`
	out, err := json.Marshal(sc.json([]byte(in)))
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	for _, leak := range []string{"Secret", "hello there", "Alice", "real.example", "bob@other", "mail.real"} {
		if strings.Contains(strings.ToLower(got), strings.ToLower(leak)) {
			t.Errorf("leaked %q: %s", leak, got)
		}
	}
	for _, keep := range []string{`"id":"e1"`, `"state":"c1:9"`, `"size":120`, `"$seen":true`, "mailflare.example.com"} {
		if !strings.Contains(got, keep) {
			t.Errorf("lost %q: %s", keep, got)
		}
	}
	// Same address / Message-ID -> same placeholder everywhere.
	// (Which address becomes user1 depends on map iteration order.)
	alice, person := sc.addrs["alice@real.example"], sc.names["alice@real.example"]
	if alice == "" || strings.Count(got, alice) != 3 || strings.Count(got, person) != 3 {
		t.Errorf("address placeholders not stable: %s", got)
	}
	if strings.Count(got, "msg1@example.invalid") != 2 {
		t.Errorf("message-id placeholders not stable: %s", got)
	}
}

func TestMethodNames(t *testing.T) {
	req := []byte(`{"using":[],"methodCalls":[["Email/changes",{},"c"],["Mailbox/changes",{},"m"]]}`)
	if got := strings.Join(methodNames(req), "+"); got != "Email/changes+Mailbox/changes" {
		t.Fatalf("got %q", got)
	}
}
