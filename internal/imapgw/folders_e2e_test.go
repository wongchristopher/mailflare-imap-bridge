package imapgw

import (
	"bufio"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

// Folder names as real clients meet them: non-ASCII names and "&" travel in modified
// UTF-7 (RFC 3501 §5.1.3), names made by clients reach Mailflare exactly, and names
// that differ only in case are handled without renaming a folder under a client.

func folderNamesOf(t *testing.T, cl *imapclient.Client) []string {
	t.Helper()
	list, err := cl.List("", "*", nil).Collect()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range list {
		out = append(out, m.Mailbox)
	}
	slices.Sort(out)
	return out
}

func mailflareFolder(f *mailflaretest.Server, name string) (string, bool) {
	for _, m := range f.Mailboxes() {
		if m.ParentID == "1" && m.Name == name {
			return m.ID, true
		}
	}
	return "", false
}

// rawList logs in over a plain connection and returns the LIST response lines as sent.
func rawList(t *testing.T, addr string) []string {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	r := bufio.NewReader(c)
	r.ReadString('\n') // greeting
	fmt.Fprintf(c, "a LOGIN alex@example.com pw\r\nb LIST \"\" *\r\n")
	var lines []string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("raw LIST: %v (got %q)", err, lines)
		}
		if strings.HasPrefix(line, "* LIST") {
			lines = append(lines, strings.TrimRight(line, "\r\n"))
		}
		if strings.HasPrefix(line, "b ") {
			return lines
		}
	}
}

func TestUnicodeFolders(t *testing.T) {
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	t.Cleanup(f.Close)
	f.AddFolder("1-u", "Ünïcødé", "1")
	f.AddFolder("1-j", "日本", "1")
	f.AddFolder("1-r", "R&D", "1")
	f.AddFolder("1-s", "Spaß/Fun", "1")
	f.AddFolder("1-e", "🎉 Party", "1")
	id := f.Deliver("1-inbox", msg(0, "alex@example.com"))
	b := startBridge(t, f, t.TempDir(), "alex@example.com")
	b.login("alex@example.com", "pw")
	cl := b.imap("alex@example.com", "pw")

	got := folderNamesOf(t, cl)
	for _, want := range []string{"Ünïcødé", "日本", "R&D", "Spaß_Fun", "🎉 Party"} {
		if !slices.Contains(got, want) {
			t.Errorf("%q not listed: %q", want, got)
		}
	}
	// On the wire: modified UTF-7, "&" as "&-", nothing raw.
	raw := strings.Join(rawList(t, b.imapAddr), "\n")
	for _, enc := range []string{`"R&-D"`, `"&ANw-n&AO8-c&APg-d&AOk-"`, `"&ZeVnLA-"`} {
		if !strings.Contains(raw, enc) {
			t.Errorf("LIST lacks %s:\n%s", enc, raw)
		}
	}
	for _, r := range raw {
		if r > 0x7e {
			t.Fatalf("raw non-ASCII on the wire:\n%s", raw)
		}
	}

	// MOVE into a folder with "&" in its name reaches the right Mailflare folder.
	if _, err := cl.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := cl.Move(imap.SeqSetNum(1), "R&D").Wait(); err != nil {
		t.Fatalf("MOVE to R&D: %v", err)
	}
	if e, _ := f.Email(id); e.Mailbox != "1-r" {
		t.Fatalf("message in %q in Mailflare, want R&D", e.Mailbox)
	}

	// Client-made names arrive exactly; a 30-character Japanese name is within
	// Mailflare's 80 (JavaScript length), an 81-character one is refused cleanly.
	long := strings.Repeat("語", 30)
	for _, name := range []string{"Café & Co", long} {
		if err := cl.Create(name, nil).Wait(); err != nil {
			t.Fatalf("CREATE %q: %v", name, err)
		}
		if _, ok := mailflareFolder(f, name); !ok {
			t.Fatalf("CREATE %q: not in Mailflare", name)
		}
	}
	if err := cl.Create(strings.Repeat("x", 81), nil).Wait(); err == nil {
		t.Error("CREATE of an 81-character name accepted")
	}
	if err := cl.Rename("日本", "日本語 & more", nil).Wait(); err != nil {
		t.Fatalf("RENAME: %v", err)
	}
	if fid, ok := mailflareFolder(f, "日本語 & more"); !ok || fid != "1-j" {
		t.Fatalf("RENAME not in Mailflare (%q)", fid)
	}

	// Everything survives a full resync and a restart unchanged.
	before := folderNamesOf(t, cl)
	forgetChanges(f, id)
	b.poll("alex@example.com")
	if after := folderNamesOf(t, b.imap("alex@example.com", "pw")); !slices.Equal(before, after) {
		t.Fatalf("after resync:\n%q\nwas\n%q", after, before)
	}
	b.stop()
	b2 := startBridge(t, f, b.dir, "alex@example.com")
	b2.login("alex@example.com", "pw")
	if after := folderNamesOf(t, b2.imap("alex@example.com", "pw")); !slices.Equal(before, after) {
		t.Fatalf("after restart:\n%q\nwas\n%q", after, before)
	}
}

// Mailflare allows folders whose names differ only in case; IMAP clients on
// case-insensitive systems can't tell them apart, so the bridge shows the second one
// as "u.<name>". A client must not create such a pair itself: its new folder would be
// renamed under it at the next folder sync.
func TestCaseOnlyFolderNames(t *testing.T) {
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	t.Cleanup(f.Close)
	f.AddFolder("1-p", "Projects", "1")
	f.Deliver("1-inbox", msg(0, "alex@example.com"))
	b := startBridge(t, f, t.TempDir(), "alex@example.com")
	b.login("alex@example.com", "pw")
	cl := b.imap("alex@example.com", "pw")

	err := cl.Create("projects", nil).Wait()
	b.poll("alex@example.com")
	names := folderNamesOf(t, b.imap("alex@example.com", "pw"))
	if err == nil {
		if !slices.Contains(names, "projects") {
			t.Fatalf("the client's new folder %q was renamed: %q", "projects", names)
		}
	} else if _, made := mailflareFolder(f, "projects"); made {
		t.Fatal("CREATE refused but the folder was made in Mailflare")
	}
	// Renaming into a case-only clash is the same.
	if err := cl.Create("Other", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	err = cl.Rename("Other", "PROJECTS", nil).Wait()
	b.poll("alex@example.com")
	names = folderNamesOf(t, b.imap("alex@example.com", "pw"))
	if err == nil && !slices.Contains(names, "PROJECTS") {
		t.Fatalf("the client's renamed folder was renamed again: %q", names)
	}
	// A folder's own name in another case is not a clash.
	if err := cl.Rename("Other", "OTHER", nil).Wait(); err != nil {
		t.Fatalf("RENAME to its own name in capitals: %v", err)
	}
	// A pair made in Mailflare (web UI) shows both, one prefixed, stable.
	f.AddFolder("1-p2", "PROJECTS!", "1")
	f.RenameFolder("1-p2", "projects")
	b.poll("alex@example.com")
	names = folderNamesOf(t, b.imap("alex@example.com", "pw"))
	if !slices.Contains(names, "Projects") || !slices.Contains(names, "u.projects") {
		t.Fatalf("web-made pair: %q", names)
	}
}
