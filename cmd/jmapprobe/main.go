// jmapprobe logs into Mailflare's JMAP API with an app password and reports what
// the bridge has to work with: the session limits, folders, how changes are reported
// and (with -send-test) how a send is rebuilt. It is a diagnostic for Mailflare
// installs; the bridge itself does not use it.
//
//	MAILFLARE_URL=https://mail.example.com MAILFLARE_USER=me@example.com \
//	MAILFLARE_APP_PASSWORD=... jmapprobe [-list [-download-all]] [-watch 5m] [-record dir] [-send-test]
//
// Credentials come only from the environment so they never land in shell history.
// MAILFLARE_USER is the address to probe (the IMAP username); the key may reach others.
package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"mailflare-imap-bridge/internal/jmap"
	"mailflare-imap-bridge/internal/mailflare"
)

type opts struct {
	user        string
	n           int
	download    bool
	list        bool
	downloadAll bool
	watch       time.Duration
	every       time.Duration
	sendTest    bool
}

func main() {
	baseURL := flag.String("url", os.Getenv("MAILFLARE_URL"), "Mailflare base URL")
	var o opts
	flag.IntVar(&o.n, "n", 5, "number of newest inbox messages to list")
	flag.BoolVar(&o.download, "download", true, "download the newest inbox message and compare its raw size to JMAP size")
	flag.BoolVar(&o.list, "list", false, "page through every message in every folder of the address and report consistency")
	flag.BoolVar(&o.downloadAll, "download-all", false, "with -list: download every message, compare raw vs JMAP size, and re-download a few to check byte stability")
	flag.DurationVar(&o.watch, "watch", 0, "poll Email/changes + Mailbox/changes for this long and print each change (e.g. 5m)")
	flag.DurationVar(&o.every, "every", 10*time.Second, "poll interval for -watch")
	flag.BoolVar(&o.sendTest, "send-test", false, "SENDS REAL MAIL: one message with an attachment from MAILFLARE_USER to itself, then compares draft, Sent and delivered copies")
	record := flag.String("record", "", "write scrubbed JMAP request/response transcripts to this directory")
	flag.Parse()

	user, pass := os.Getenv("MAILFLARE_USER"), os.Getenv("MAILFLARE_APP_PASSWORD")
	if *baseURL == "" || pass == "" || user == "" {
		fmt.Fprintln(os.Stderr, "set MAILFLARE_URL, MAILFLARE_USER (the address to probe) and MAILFLARE_APP_PASSWORD")
		os.Exit(2)
	}
	o.user = user
	ctx, cancel := context.WithTimeout(context.Background(), o.watch+10*time.Minute)
	defer cancel()

	c := jmap.New(*baseURL, user, pass)
	c.HTTP.Timeout = 60 * time.Second
	if *record != "" {
		r, err := newRecorder(*record, *baseURL)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		c.Trace = r.trace
	}
	if err := run(ctx, c, o); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		switch {
		case errors.Is(err, jmap.ErrUnauthorized):
			os.Exit(3)
		case isScopeErr(err):
			os.Exit(4)
		}
		os.Exit(1)
	}
}

func run(ctx context.Context, c *jmap.Client, o opts) error {
	s, err := c.Session(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("session: user=%q state=%s\n  api=%s\n  download=%s\n  eventsource=%s\n",
		s.Username, s.State, s.APIURL, s.DownloadURL, s.EventSourceURL)
	caps := make([]string, 0, len(s.Capabilities))
	for k := range s.Capabilities {
		caps = append(caps, k)
	}
	sort.Strings(caps)
	fmt.Println("capabilities:")
	for _, k := range caps {
		fmt.Printf("  %s %s\n", k, s.Capabilities[k])
	}
	fmt.Println("accounts:")
	for id, a := range s.Accounts {
		fmt.Printf("  %s name=%q personal=%v readonly=%v\n", id, a.Name, a.IsPersonal, a.IsReadOnly)
	}
	if err := mailflare.CheckAccounts(s); err != nil {
		return err
	}
	var acct string
	for id := range s.Accounts {
		acct = id
	}
	p := &prober{c: c, acct: acct, using: []string{jmap.CapCore, jmap.CapMail}}

	if err := p.mailboxes(ctx, o.user); err != nil {
		return err
	}
	if err := p.summary(ctx, o); err != nil {
		return err
	}
	if o.list {
		if err := p.listAll(ctx, o.downloadAll); err != nil {
			return err
		}
	}
	if o.sendTest {
		if err := p.sendTest(ctx); err != nil {
			return err
		}
	}
	if o.watch > 0 {
		return p.watchChanges(ctx, o.watch, o.every)
	}
	return nil
}

type prober struct {
	c     *jmap.Client
	acct  string
	using []string

	scope      mailflare.Scope
	folders    []jmap.Mailbox    // children of the scoped root, in server order
	names      map[string]string // mailbox id -> name (all visible mailboxes)
	inbox      string
	mboxState  string
	emailState string
}

func (p *prober) call(ctx context.Context, name string, args map[string]any, out any) error {
	args["accountId"] = p.acct
	inv, err := jmap.NewCall(name, "c", args)
	if err != nil {
		return err
	}
	resp, err := p.c.Call(ctx, p.using, inv)
	if err != nil {
		return err
	}
	return resp.Decode("c", out)
}

func (p *prober) mailboxes(ctx context.Context, user string) error {
	var mbs jmap.GetResponse[jmap.Mailbox]
	if err := p.call(ctx, "Mailbox/get", map[string]any{}, &mbs); err != nil {
		return err
	}
	p.mboxState = mbs.State
	p.names = map[string]string{}
	fmt.Printf("\nmailboxes (state %s):\n", mbs.State)
	for _, m := range mbs.List {
		p.names[m.ID] = m.Name
		fmt.Printf("  %-24s role=%-8s total=%-6d unread=%-5d id=%s parent=%s\n",
			m.Name, deref(m.Role), m.TotalEmails, m.UnreadEmails, m.ID, deref(m.ParentID))
	}
	// The username picks one address out of those the key reaches.
	scope, err := mailflare.ResolveScope(mbs.List, user)
	if err != nil {
		return err
	}
	p.scope = scope
	for _, m := range mbs.List {
		if deref(m.ParentID) == scope.Root.ID {
			p.folders = append(p.folders, m)
			if deref(m.Role) == "inbox" {
				p.inbox = m.ID
			}
		}
	}
	fmt.Printf("scope: %s (root %s, %d folders)\n", scope.Address, scope.Root.ID, len(p.folders))
	return nil
}

// summary is the original quick look: newest inbox messages, one Email/changes, one download.
func (p *prober) summary(ctx context.Context, o opts) error {
	if p.inbox == "" {
		fmt.Println("  (no inbox role found)")
		return nil
	}
	var qr jmap.QueryResponse
	if err := p.call(ctx, "Email/query", map[string]any{
		"filter":         map[string]any{"inMailbox": p.inbox},
		"sort":           []map[string]any{{"property": "receivedAt", "isAscending": false}},
		"limit":          o.n,
		"calculateTotal": true,
	}, &qr); err != nil {
		return err
	}
	fmt.Printf("\ninbox query: total=%d queryState=%s\n", derefInt(qr.Total), qr.QueryState)
	if len(qr.IDs) == 0 {
		return nil
	}
	emails, state, err := p.getEmails(ctx, qr.IDs)
	if err != nil {
		return err
	}
	p.emailState = state
	fmt.Printf("newest %d by receivedAt, in query order (Email state %s):\n", len(qr.IDs), state)
	for _, id := range qr.IDs {
		e, ok := emails[id]
		if !ok {
			fmt.Printf("  %s (not returned by Email/get)\n", id)
			continue
		}
		fmt.Printf("  %s  %-30.30s  %-40.40q  jmapSize=%d keywords=%v\n",
			e.ReceivedAt.Format(time.RFC3339), fromOf(e), e.Subject, e.Size, keys(e.Keywords))
	}

	var cr jmap.ChangesResponse
	if err := p.call(ctx, "Email/changes", map[string]any{"sinceState": state, "maxChanges": 50}, &cr); err != nil {
		fmt.Printf("Email/changes: %v\n", err)
	} else {
		fmt.Printf("Email/changes since current state: created=%d updated=%d destroyed=%d newState=%s\n",
			len(cr.Created), len(cr.Updated), len(cr.Destroyed), cr.NewState)
	}

	if o.download {
		e := emails[qr.IDs[0]]
		n, sum, err := p.download(ctx, e.BlobID)
		if err != nil {
			return fmt.Errorf("download %s: %w", e.BlobID, err)
		}
		fmt.Printf("raw download of newest message: %d bytes (JMAP size %d) sha256=%x\n", n, e.Size, sum)
	}
	return nil
}

var emailProps = []string{"id", "blobId", "mailboxIds", "keywords", "size", "receivedAt", "messageId", "subject", "from"}

// getEmails fetches ids in chunks of 200 (Mailflare's maxObjectsInGet) and returns them by id:
// Email/get does not return them in request order.
func (p *prober) getEmails(ctx context.Context, ids []string) (map[string]jmap.Email, string, error) {
	out := make(map[string]jmap.Email, len(ids))
	state := ""
	for i := 0; i < len(ids); i += 200 {
		chunk := ids[i:min(i+200, len(ids))]
		var g jmap.GetResponse[jmap.Email]
		if err := p.call(ctx, "Email/get", map[string]any{"ids": chunk, "properties": emailProps}, &g); err != nil {
			return nil, "", err
		}
		for _, e := range g.List {
			out[e.ID] = e
		}
		state = g.State
	}
	return out, state, nil
}

type listed struct {
	email  jmap.Email
	folder string
}

// listAll pages through every folder of the address (Email/query, 200 at a time) and reports:
// counts vs Mailbox totals, Email/get order, messages in several folders, Message-ID gaps and
// duplicates, and optionally raw-vs-JMAP sizes and byte stability.
func (p *prober) listAll(ctx context.Context, downloadAll bool) error {
	fmt.Printf("\n== full listing of %s\n", p.scope.Address)
	start := time.Now()
	all := map[string]listed{}
	var multi, getOrderDiffs, missing, noMsgID int
	byMsgID := map[string]int{}
	var jmapBytes int64
	calls := 0
	for _, f := range p.folders {
		ids, pages, err := p.queryFolder(ctx, f.ID)
		if err != nil {
			return fmt.Errorf("query %s: %w", f.Name, err)
		}
		calls += pages
		for i := 0; i < len(ids); i += 200 {
			chunk := ids[i:min(i+200, len(ids))]
			var g jmap.GetResponse[jmap.Email]
			if err := p.call(ctx, "Email/get", map[string]any{"ids": chunk, "properties": emailProps}, &g); err != nil {
				return fmt.Errorf("get %s: %w", f.Name, err)
			}
			calls++
			missing += len(g.NotFound)
			for j, e := range g.List {
				if j < len(chunk) && chunk[j] != e.ID {
					getOrderDiffs++
				}
				if _, seen := all[e.ID]; seen {
					multi++
				}
				all[e.ID] = listed{e, f.Name}
				if len(e.MailboxIDs) != 1 {
					multi++
				}
				jmapBytes += e.Size
				if len(e.MessageID) == 0 {
					noMsgID++
				} else {
					byMsgID[e.MessageID[0]]++
				}
			}
			p.emailState = g.State
		}
		status := "ok"
		if len(ids) != f.TotalEmails {
			status = fmt.Sprintf("MISMATCH (Mailbox.totalEmails=%d)", f.TotalEmails)
		}
		fmt.Printf("  %-12s role=%-8s listed=%-5d %s\n", f.Name, deref(f.Role), len(ids), status)
	}
	dupMsgIDs := 0
	for _, n := range byMsgID {
		if n > 1 {
			dupMsgIDs++
		}
	}
	fmt.Printf("listed %d messages in %d requests, %s\n", len(all), calls, time.Since(start).Round(time.Millisecond))
	fmt.Printf("  Email/get returned out of request order: %d positions\n", getOrderDiffs)
	fmt.Printf("  in more than one folder: %d   notFound: %d\n", multi, missing)
	fmt.Printf("  no Message-ID: %d   Message-IDs shared by several messages: %d\n", noMsgID, dupMsgIDs)
	fmt.Printf("  sum of JMAP sizes: %d bytes\n", jmapBytes)

	if downloadAll {
		return p.downloadAll(ctx, all)
	}
	return nil
}

// queryFolder pages Email/query over one folder, newest first, 200 ids a page.
func (p *prober) queryFolder(ctx context.Context, folderID string) (ids []string, pages int, err error) {
	for pos := 0; ; pos += 200 {
		var qr jmap.QueryResponse
		if err := p.call(ctx, "Email/query", map[string]any{
			"filter":         map[string]any{"inMailbox": folderID},
			"sort":           []map[string]any{{"property": "receivedAt", "isAscending": false}},
			"position":       pos,
			"limit":          200,
			"calculateTotal": true,
		}, &qr); err != nil {
			return nil, pages, err
		}
		pages++
		ids = append(ids, qr.IDs...)
		if len(qr.IDs) < 200 || (qr.Total != nil && len(ids) >= *qr.Total) {
			return ids, pages, nil
		}
	}
}

func (p *prober) downloadAll(ctx context.Context, all map[string]listed) error {
	ids := make([]string, 0, len(all))
	for id := range all {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	type result struct {
		id  string
		n   int64
		sum [32]byte
		err error
	}
	start := time.Now()
	results := make([]result, len(ids))
	sem := make(chan struct{}, 4) // Mailflare maxConcurrentRequests
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			n, sum, err := p.download(ctx, all[id].email.BlobID)
			results[i] = result{id, n, sum, err}
		}()
	}
	wg.Wait()
	var rawBytes int64
	var bigger, smaller, equal, failed int
	for _, r := range results {
		if r.err != nil {
			failed++
			fmt.Printf("  download %s: %v\n", r.id, r.err)
			continue
		}
		rawBytes += r.n
		switch js := all[r.id].email.Size; {
		case r.n > js:
			bigger++
		case r.n < js:
			smaller++
		default:
			equal++
		}
	}
	fmt.Printf("downloaded %d messages, %d bytes, %s (4 at a time)\n", len(ids)-failed, rawBytes, time.Since(start).Round(time.Millisecond))
	fmt.Printf("  raw vs JMAP size: raw larger %d, raw smaller %d, equal %d, failed %d\n", bigger, smaller, equal, failed)

	// Byte stability: the same blob must download identically.
	unstable := 0
	for i, r := range results {
		if i >= 5 || r.err != nil {
			break
		}
		n, sum, err := p.download(ctx, all[r.id].email.BlobID)
		if err != nil || n != r.n || sum != r.sum {
			unstable++
			fmt.Printf("  re-download of %s differs (%d vs %d bytes, err %v)\n", r.id, n, r.n, err)
		}
	}
	fmt.Printf("  re-downloaded %d: %d differed\n", min(5, len(results)), unstable)
	return nil
}

func (p *prober) download(ctx context.Context, blobID string) (int64, [32]byte, error) {
	var sum [32]byte
	body, err := p.c.Download(ctx, p.acct, blobID)
	if err != nil {
		return 0, sum, err
	}
	defer body.Close()
	h := sha256.New()
	n, err := io.Copy(h, body)
	copy(sum[:], h.Sum(nil))
	return n, sum, err
}

// watchChanges polls Email/changes and Mailbox/changes, and for every created or updated
// email shows what changed (folder, keywords) against what it knew before. Answers
// It shows whether a folder move is reported as `updated`, and how fast.
func (p *prober) watchChanges(ctx context.Context, d, every time.Duration) error {
	// Baseline: every message of the address with its folder and keywords.
	var ids []string
	for _, f := range p.folders {
		fids, _, err := p.queryFolder(ctx, f.ID)
		if err != nil {
			return err
		}
		ids = append(ids, fids...)
	}
	known, state, err := p.getEmails(ctx, ids)
	if err != nil {
		return err
	}
	p.emailState = state
	fmt.Printf("\n== watching for %s, polling every %s (baseline %d messages, Email state %s, Mailbox state %s)\n",
		d, every, len(known), p.emailState, p.mboxState)

	start := time.Now()
	deadline := start.Add(d)
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		if err := p.pollOnce(ctx, known, start); err != nil {
			fmt.Printf("[%s] poll error: %v\n", since(start), err)
		}
		if time.Now().After(deadline) {
			fmt.Printf("[%s] watch done\n", since(start))
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func (p *prober) pollOnce(ctx context.Context, known map[string]jmap.Email, start time.Time) error {
	ec, _ := jmap.NewCall("Email/changes", "e", map[string]any{"accountId": p.acct, "sinceState": p.emailState, "maxChanges": 200})
	mc, _ := jmap.NewCall("Mailbox/changes", "m", map[string]any{"accountId": p.acct, "sinceState": p.mboxState, "maxChanges": 200})
	resp, err := p.c.Call(ctx, p.using, ec, mc)
	if err != nil {
		return err
	}
	var mcr jmap.ChangesResponse
	if err := resp.Decode("m", &mcr); err != nil {
		fmt.Printf("[%s] Mailbox/changes: %v\n", since(start), err)
	} else if mcr.NewState != p.mboxState {
		fmt.Printf("[%s] Mailbox/changes %s -> %s: created=%v updated=%v destroyed=%v more=%v\n", since(start),
			p.mboxState, mcr.NewState, p.mbNames(mcr.Created), p.mbNames(mcr.Updated), mcr.Destroyed, mcr.HasMoreChanges)
		p.mboxState = mcr.NewState
	}
	var ecr jmap.ChangesResponse
	if err := resp.Decode("e", &ecr); err != nil {
		fmt.Printf("[%s] Email/changes: %v\n", since(start), err)
		return nil
	}
	if ecr.NewState == p.emailState {
		return nil
	}
	fmt.Printf("[%s] Email/changes %s -> %s: created=%d updated=%d destroyed=%d more=%v\n", since(start),
		p.emailState, ecr.NewState, len(ecr.Created), len(ecr.Updated), len(ecr.Destroyed), ecr.HasMoreChanges)
	p.emailState = ecr.NewState
	ids := append(append([]string{}, ecr.Created...), ecr.Updated...)
	if len(ids) > 0 {
		emails, _, err := p.getEmails(ctx, ids)
		if err != nil {
			return err
		}
		for _, id := range ids {
			now, ok := emails[id]
			if !ok {
				fmt.Printf("    %s: listed as changed but Email/get says notFound\n", id)
				continue
			}
			before, had := known[id]
			kind := "updated"
			if !had {
				kind = "new"
			}
			fmt.Printf("    %-7s %s %-30.30q folder %s -> %s, keywords %v -> %v\n", kind, id, now.Subject,
				p.folderOf(before), p.folderOf(now), keys(before.Keywords), keys(now.Keywords))
			known[id] = now
		}
	}
	for _, id := range ecr.Destroyed {
		fmt.Printf("    destroyed %s %q (was in %s)\n", id, known[id].Subject, p.folderOf(known[id]))
		delete(known, id)
	}
	return nil
}

func (p *prober) folderOf(e jmap.Email) string {
	var out []string
	for id, in := range e.MailboxIDs {
		if in {
			if n, ok := p.names[id]; ok {
				out = append(out, n)
			} else {
				out = append(out, id)
			}
		}
	}
	if len(out) == 0 {
		return "-"
	}
	sort.Strings(out)
	return strings.Join(out, "+")
}

func (p *prober) mbNames(ids []string) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id
		if n, ok := p.names[id]; ok {
			out[i] = n
		}
	}
	return out
}

func since(t time.Time) string { return time.Since(t).Round(time.Second).String() }

func fromOf(e jmap.Email) string {
	if len(e.From) > 0 {
		return e.From[0].Email
	}
	return ""
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func derefInt(n *int) int {
	if n == nil {
		return -1
	}
	return *n
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		if v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func isScopeErr(err error) bool {
	for _, e := range []error{mailflare.ErrNoAddress, mailflare.ErrMultipleAccounts, mailflare.ErrAddressMismatch} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}
