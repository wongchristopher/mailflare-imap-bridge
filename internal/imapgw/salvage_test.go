package imapgw

import (
	"encoding/json"
	"maps"
	"testing"
)

// salvageState reads back every entry of an intact file, the intact entries of a damaged
// one, and never invents an entry.
func TestSalvageState(t *testing.T) {
	st := syncState{EmailState: "c1:9:fp", MailboxState: "m", Folders: map[string]Folder{
		"1-inbox": {ID: "1-inbox", Name: []string{"INBOX"}, Role: "inbox"},
		"1-x":     {ID: "1-x", Name: []string{`Qu"o\te ü`}},
	}, Messages: map[string]known{}}
	for _, id := range []string{"e1", `we"ird\id`, "e3", "Mabc-123_ü"} {
		st.Messages[id] = known{F: "1-inbox", K: kSeen}
	}
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	got := salvageState(data)
	if !maps.Equal(got.Messages, st.Messages) || len(got.Folders) != 2 || got.Folders["1-x"].Name[0] != `Qu"o\te ü` {
		t.Fatalf("intact: %+v", got)
	}
	if got.EmailState != "" || got.MailboxState != "" {
		t.Fatal("states salvaged: the full sync must happen")
	}
	for cut := range len(data) {
		part := salvageState(data[:cut])
		for id, k := range part.Messages {
			if st.Messages[id] != k {
				t.Fatalf("cut %d: invented %q %+v", cut, id, k)
			}
		}
		for id, f := range part.Folders {
			if st.Folders[id].ID != f.ID {
				t.Fatalf("cut %d: invented folder %q", cut, id)
			}
		}
	}
}

func FuzzSalvageState(f *testing.F) {
	f.Add([]byte(`{"messages":{"e1":{"f":"a","k":1}},"folders":{"a":{"ID":"a","Name":["A"],"Attr":"","Role":""}}}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		st := salvageState(data)
		for id := range st.Messages {
			if id == "" {
				t.Fatal("empty id")
			}
		}
	})
}
