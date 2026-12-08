package imapgw

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"

	"mailflare-imap-bridge/internal/mailflare"
	"mailflare-imap-bridge/internal/mailflare/mailflaretest"
)

// The bridge runs in a container capped at 192 MB (deploy/install.sh). The first sync
// of a mailbox full of large messages (photos) must not hold many of them in memory at
// once: the sync works in batches, and a batch must be bounded by size, not only by
// count.

// heapPeak samples the live Go heap until stop is called, and returns the peak.
func heapPeak() (stop func() uint64) {
	var mu sync.Mutex
	var peak uint64
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		var ms runtime.MemStats
		for {
			runtime.ReadMemStats(&ms)
			mu.Lock()
			peak = max(peak, ms.HeapAlloc)
			mu.Unlock()
			select {
			case <-done:
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}()
	return func() uint64 {
		close(done)
		<-finished
		mu.Lock()
		defer mu.Unlock()
		return peak
	}
}

func bigMessage(i, size int) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "From: far@example.org\r\nTo: alex@example.com\r\nSubject: photo %d\r\nMessage-ID: <big%d@example.org>\r\nDate: Mon, 1 Jun 2026 10:00:00 +0000\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nsee attached\r\n--b\r\nContent-Type: image/jpeg; name=p.jpg\r\nContent-Transfer-Encoding: base64\r\n\r\n", i, i)
	line := bytes.Repeat([]byte{'A' + byte(i%26)}, 76)
	for b.Len() < size {
		b.Write(line)
		b.WriteString("\r\n")
	}
	b.WriteString("--b--\r\n")
	return b.Bytes()
}

func TestFirstSyncMemoryBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("moves 300 MB through the sync")
	}
	const n, size = 60, 5 << 20 // 300 MB of mail
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	t.Cleanup(f.Close)
	for i := range n {
		f.Deliver("1-inbox", bigMessage(i, size))
	}
	b := startBridge(t, f, t.TempDir(), "alex@example.com")
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	base := ms.HeapAlloc // the fake's copy of the mail, the bridge at rest
	// Collect garbage as GOMEMLIMIT would in the container, so the peak measures what
	// the sync really holds, not what the collector hasn't freed yet.
	old := debug.SetMemoryLimit(int64(base) + 64<<20)
	t.Cleanup(func() { debug.SetMemoryLimit(old) })
	stop := heapPeak()
	b.login("alex@example.com", "pw")
	peak := stop()
	growth := (peak - min(peak, base)) >> 20
	t.Logf("heap: base %d MB, peak %d MB, growth %d MB", base>>20, peak>>20, growth)
	if v := view(t, b.imap("alex@example.com", "pw"), "INBOX", false); len(v.uids) != n {
		t.Fatalf("INBOX has %d messages", len(v.uids))
	}
	// The fake copies each download too; the bound leaves room for that.
	if growth > 100 {
		t.Fatalf("the first sync grew the heap by %d MB for %d messages of %d MB", growth, n, size>>20)
	}
}

// A message over the download cap is not held in memory and not shown, and it doesn't
// stop the rest of the mailbox from syncing, then or later.
func TestOversizedMessageSkipped(t *testing.T) {
	old := mailflare.MaxDownload
	mailflare.MaxDownload = 4096
	t.Cleanup(func() { mailflare.MaxDownload = old })
	fastBackoff(t)
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	t.Cleanup(f.Close)
	f.Deliver("1-inbox", msg(0, "alex@example.com"))
	f.Deliver("1-inbox", bigMessage(1, 100_000))
	f.Deliver("1-inbox", msg(2, "alex@example.com"))
	dir := t.TempDir()
	b := startBridge(t, f, dir, "alex@example.com")
	b.login("alex@example.com", "pw")
	cl := b.imap("alex@example.com", "pw")
	v := view(t, cl, "INBOX", false)
	// Downloads are spooled to disk while they arrive; nothing is left there afterwards.
	filepath.WalkDir(dir, func(p string, d os.DirEntry, _ error) error {
		if strings.Contains(p, ".spool") {
			t.Errorf("spool left behind: %s", p)
		}
		return nil
	})
	if len(v.uids) != 2 {
		t.Fatalf("INBOX has %d messages, want the 2 small ones", len(v.uids))
	}
	if _, ok := v.byMsgID["<big1@example.org>"]; ok {
		t.Fatal("the oversized message is shown")
	}
	f.Deliver("1-inbox", msg(3, "alex@example.com"))
	b.poll("alex@example.com")
	if v := view(t, cl, "INBOX", false); len(v.uids) != 3 {
		t.Fatalf("after a later delivery INBOX has %d messages, want 3", len(v.uids))
	}
}

// The largest message Mailflare accepts (25 MB of attachments is about 34 MB of base64)
// must sync in the container's memory, whole: it is not skipped, and it doesn't push the
// heap past what GOMEMLIMIT (150 MiB) leaves room for.
func TestLargestMailflareMessage(t *testing.T) {
	if testing.Short() {
		t.Skip("moves a 35 MB message through the sync")
	}
	f := mailflaretest.New("pw", "Alex <alex@example.com>")
	t.Cleanup(f.Close)
	f.Deliver("1-inbox", bigMessage(1, 35<<20))
	b := startBridge(t, f, t.TempDir(), "alex@example.com")
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	base := ms.HeapAlloc
	old := debug.SetMemoryLimit(int64(base) + 100<<20)
	t.Cleanup(func() { debug.SetMemoryLimit(old) })
	stop := heapPeak()
	b.login("alex@example.com", "pw")
	peak := stop()
	growth := (peak - min(peak, base)) >> 20
	t.Logf("heap: base %d MB, peak %d MB, growth %d MB", base>>20, peak>>20, growth)
	if v := view(t, b.imap("alex@example.com", "pw"), "INBOX", false); len(v.uids) != 1 {
		t.Fatalf("INBOX has %d messages: the largest message Mailflare accepts is not shown", len(v.uids))
	}
	if growth > 110 { // the fake's copy of each download is included
		t.Fatalf("a 35 MB message grew the heap by %d MB", growth)
	}
}
