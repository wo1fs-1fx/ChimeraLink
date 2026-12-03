package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"chimeralink/internal/config"
	"chimeralink/internal/platform"
	"chimeralink/internal/protocol"
	"chimeralink/internal/transfer"
)

func snap(dir transfer.Direction, kind protocol.TransferKind, state transfer.State) transfer.Snapshot {
	return transfer.Snapshot{
		ID: testXferID, Direction: dir, Kind: kind, State: state,
		Peer:  transfer.PeerRef{ID: testPeerID, Name: "Gaming PC", Platform: protocol.PlatformWindows},
		Items: []protocol.ItemSummary{{Name: "Photos", Dir: true, Files: 12, Size: 1 << 20}}, FileCount: 12, TotalBytes: 1 << 20,
		VerifyCode: "482 913",
	}
}

func TestSummary(t *testing.T) {
	tests := []struct {
		s    transfer.Snapshot
		want string
	}{
		{transfer.Snapshot{Kind: protocol.KindText, Text: "hi"}, "a text snippet"},
		{transfer.Snapshot{Kind: protocol.KindFiles, Items: []protocol.ItemSummary{{Name: "report.pdf", Files: 1}}}, "report.pdf"},
		{transfer.Snapshot{Kind: protocol.KindFiles, Items: []protocol.ItemSummary{{Name: "Photos", Dir: true, Files: 12}}}, "Photos (12 files)"},
		{transfer.Snapshot{Kind: protocol.KindFiles, Items: []protocol.ItemSummary{{Name: "One", Dir: true, Files: 1}}}, "One (1 file)"},
		{transfer.Snapshot{Kind: protocol.KindFiles, Items: []protocol.ItemSummary{{Name: "Empty", Dir: true}}}, "Empty (empty folder)"},
		{transfer.Snapshot{Kind: protocol.KindFiles, Items: []protocol.ItemSummary{{Name: "a"}, {Name: "b"}, {Name: "c"}}}, "3 items"},
		{transfer.Snapshot{Kind: protocol.KindFiles, Items: []protocol.ItemSummary{{Name: "evil\nname\x1b[31m.txt", Files: 1}}}, "evil name[31m.txt"},
		{transfer.Snapshot{Kind: protocol.KindFiles, FileCount: 2}, "2 files"},
		// Items holds only the first items; ItemCount is the total.
		{transfer.Snapshot{Kind: protocol.KindFiles, Items: manyItems(50), ItemCount: 120, FileCount: 4000}, "120 items"},
		{transfer.Snapshot{Kind: protocol.KindFiles, Items: []protocol.ItemSummary{{Name: "report.pdf", Files: 1}}, ItemCount: 1}, "report.pdf"},
		{transfer.Snapshot{Kind: protocol.KindFiles, Items: manyItems(3), ItemCount: 3}, "3 items"},
		{transfer.Snapshot{Kind: protocol.KindFiles, ItemCount: 1, FileCount: 7}, "1 item"},
	}
	for _, tc := range tests {
		if got := Summary(tc.s); got != tc.want {
			t.Errorf("Summary(%d of %d items) = %q, want %q", len(tc.s.Items), tc.s.ItemCount, got, tc.want)
		}
	}
}

// manyItems returns n file items.
func manyItems(n int) []protocol.ItemSummary {
	items := make([]protocol.ItemSummary, n)
	for i := range items {
		items[i] = protocol.ItemSummary{Name: fmt.Sprintf("file-%03d.jpg", i), Files: 1, Size: 100}
	}
	return items
}

func TestTextHelpers(t *testing.T) {
	if got := displayText("line one\n\tline two   end", 100); got != "line one line two end" {
		t.Errorf("displayText = %q", got)
	}
	if got := displayText(strings.Repeat("ab", 100), 10); got != "ababababa…" {
		t.Errorf("long displayText = %q", got)
	}
	if got := displayName(transfer.PeerRef{ID: testPeerID, Name: " \x00 "}); got == "" || strings.ContainsRune(got, 0) {
		t.Errorf("displayName fallback = %q", got)
	}
	if got := reasonText("not enough disk space", "x"); got != "Not enough disk space" {
		t.Errorf("reasonText = %q", got)
	}
	for n, want := range map[int64]string{0: "0 B", 999: "999 B", 1000: "1.0 KB", 12_345_678: "12.3 MB", 123_456_789: "123 MB", 5_000_000_000: "5.0 GB"} {
		if got := FormatBytes(n); got != want {
			t.Errorf("FormatBytes(%d) = %q, want %q", n, got, want)
		}
	}
	if got := escapeControl("a\nb\x1bc\td"); got != `a\nb\x1bc`+"\td" {
		t.Errorf("escapeControl = %q", got)
	}
}

// push feeds an event through the app's queue as the transfer manager would.
func push(a *App, s transfer.Snapshot, prev transfer.State) {
	a.onTransferEvent(transfer.Event{Transfer: s, PrevState: prev})
}

func TestIncomingRequestReactions(t *testing.T) {
	e := newTestEnv(t, ModeBrowser)
	events := e.openEvents(t.Context())
	events.nextNamed(t, "hello")
	// The connected window gets attention; no new window is opened.
	e.mgr.setCounts(1, 0)
	push(e.a, snap(transfer.Incoming, protocol.KindFiles, transfer.StatePending), "")
	if d := events.nextNamed(t, "transfer"); !strings.Contains(d, `"state":"pending"`) {
		t.Fatalf("transfer event = %s", d)
	}
	if d := events.nextNamed(t, "attention"); d != `{"reason":"request","transfer_id":"`+testXferID+`"}` {
		t.Fatalf("attention = %s", d)
	}
	eventually(t, "request notification", func() bool { return len(e.sys.snapshot().notes) == 1 })
	n := e.sys.snapshot().notes[0]
	if n.Body != "Gaming PC wants to send you Photos (12 files)" || n.URL != "chimeralink://open" {
		t.Fatalf("notification = %+v", n)
	}
	if d := events.nextNamed(t, "attention"); d != `{"reason":"show"}` {
		t.Fatalf("show attention = %s", d)
	}
	if w := e.sys.snapshot().windows; len(w) != 0 {
		t.Fatalf("a window was opened although one is connected: %v", w)
	}

	// Auto-accepted transfers don't ask.
	auto := snap(transfer.Incoming, protocol.KindFiles, transfer.StatePending)
	auto.AutoAccepted = true
	push(e.a, auto, "")
	// Received files: notification with a reveal link.
	done := snap(transfer.Incoming, protocol.KindFiles, transfer.StateDone)
	push(e.a, done, transfer.StateTransferring)
	eventually(t, "received notification", func() bool { return len(e.sys.snapshot().notes) == 2 })
	n = e.sys.snapshot().notes[1]
	if n.Body != "Received Photos (12 files) from Gaming PC" || n.URL != "chimeralink://reveal/"+testXferID {
		t.Fatalf("notification = %+v", n)
	}
}

func TestShowOpensWindowWhenNoneConnected(t *testing.T) {
	e := newTestEnv(t, ModeBrowser)
	e.a.show()
	e.a.show() // the first window is still starting: no second one
	eventually(t, "window", func() bool { return len(e.sys.snapshot().windows) == 1 })
	time.Sleep(50 * time.Millisecond)
	w := e.sys.snapshot().windows
	prefix := fmt.Sprintf("http://127.0.0.1:%d/#code=", e.a.uiPort)
	if len(w) != 1 || !strings.HasPrefix(w[0], prefix) || strings.Contains(w[0], e.a.token) {
		t.Fatalf("windows = %v, want one single-use launch URL without the token", w)
	}
	// The window's page trades the code for the token, once.
	var r redeemResponse
	e.call("POST", "/api/local/redeem", map[string]string{"code": strings.TrimPrefix(w[0], prefix)}, 200, &r)
	if r.Token != e.a.token {
		t.Fatalf("redeemed token = %q", r.Token)
	}
	if !strings.Contains(e.a.UIURL(), "/#token="+e.a.token) {
		t.Fatalf("UI URL = %q", e.a.UIURL())
	}
}

func TestTextAndOutgoingReactions(t *testing.T) {
	e := newTestEnv(t, ModeBrowser)
	events := e.openEvents(t.Context())
	events.nextNamed(t, "hello")

	text := snap(transfer.Incoming, protocol.KindText, transfer.StateDone)
	text.Items, text.Text = []protocol.ItemSummary{}, "https://example.com/some/long/link\nsecond line"
	push(e.a, text, "")
	if d := events.nextNamed(t, "attention"); d != `{"reason":"text","transfer_id":"`+testXferID+`"}` {
		t.Fatalf("attention = %s", d)
	}
	eventually(t, "text notification", func() bool { return len(e.sys.snapshot().notes) == 1 })
	s := e.sys.snapshot()
	if s.clipboard != text.Text {
		t.Fatalf("clipboard = %q", s.clipboard)
	}
	// The length only: the OS notification's text is handed to another program.
	if n := s.notes[0]; n.Title != "Text from Gaming PC" || n.Body != "46 characters – copied to the clipboard" {
		t.Fatalf("notification = %+v", n)
	}

	failed := snap(transfer.Outgoing, protocol.KindFiles, transfer.StateFailed)
	failed.Reason = "the connection was lost"
	push(e.a, failed, transfer.StateTransferring)
	declined := snap(transfer.Outgoing, protocol.KindFiles, transfer.StateDeclined)
	push(e.a, declined, transfer.StateWaiting)
	push(e.a, snap(transfer.Outgoing, protocol.KindFiles, transfer.StateDone), transfer.StateTransferring)
	eventually(t, "failure notifications", func() bool { return len(e.sys.snapshot().notes) == 3 })
	time.Sleep(50 * time.Millisecond)
	notes := e.sys.snapshot().notes
	if len(notes) != 3 {
		t.Fatalf("outgoing done must not notify: %+v", notes)
	}
	// Each notification is shown from its own goroutine: their order is not fixed.
	failures := notes[1:]
	slices.SortFunc(failures, func(a, b platform.Notification) int { return strings.Compare(a.Body, b.Body) })
	if failures[0].Body != "Gaming PC declined." || failures[1].Title != "Couldn't send to Gaming PC" || failures[1].Body != "The connection was lost" {
		t.Fatalf("notes = %+v", failures)
	}

	// Notifications off: nothing is shown.
	if _, err := e.a.store.Update(func(s *config.Settings) { s.Notifications, s.CopyTextToClipboard = false, false }); err != nil {
		t.Fatal(err)
	}
	push(e.a, failed, transfer.StateTransferring)
	push(e.a, text, "")
	time.Sleep(100 * time.Millisecond)
	if s := e.sys.snapshot(); len(s.notes) != 3 {
		t.Fatalf("notifications shown although disabled: %+v", s.notes[3:])
	}
}

func TestKeepAwakeFollowsActiveTransfers(t *testing.T) {
	e := newTestEnv(t, ModeHeadless)
	e.mgr.setCounts(0, 1)
	push(e.a, snap(transfer.Outgoing, protocol.KindFiles, transfer.StateWaiting), transfer.StatePreparing)
	eventually(t, "keep awake on", func() bool { return slices.Equal(e.sys.snapshot().keepAwake, []bool{true}) })
	// Progress events don't toggle anything.
	e.a.onTransferEvent(transfer.Event{Transfer: snap(transfer.Outgoing, protocol.KindFiles, transfer.StateTransferring), PrevState: transfer.StateTransferring, Progress: true})
	e.mgr.setCounts(0, 0)
	push(e.a, snap(transfer.Outgoing, protocol.KindFiles, transfer.StateDone), transfer.StateTransferring)
	eventually(t, "keep awake off", func() bool { return slices.Equal(e.sys.snapshot().keepAwake, []bool{true, false}) })
}

func TestShellNotifyBadgeAndShow(t *testing.T) {
	e := newTestEnv(t, ModeShell)
	e.mgr.setCounts(2, 0)
	push(e.a, snap(transfer.Incoming, protocol.KindFiles, transfer.StatePending), "")
	eventually(t, "shell messages", func() bool {
		out := e.out.String()
		return strings.Contains(out, `"type":"notify"`) && strings.Contains(out, `"type":"badge"`) && strings.Contains(out, `"type":"show"`)
	})
	var notify shellNotify
	var badge shellBadge
	for _, line := range strings.Split(strings.TrimSpace(e.out.String()), "\n") {
		body := strings.TrimPrefix(line, shellPrefix)
		switch {
		case strings.Contains(body, `"type":"notify"`):
			_ = json.Unmarshal([]byte(body), &notify)
		case strings.Contains(body, `"type":"badge"`):
			_ = json.Unmarshal([]byte(body), &badge)
		}
	}
	if notify.Category != "request" || notify.TransferID != testXferID || !strings.Contains(notify.Body, "wants to send you Photos (12 files)") {
		t.Fatalf("notify = %+v", notify)
	}
	if badge.Count != 2 {
		t.Fatalf("badge = %+v", badge)
	}
	if s := e.sys.snapshot(); len(s.notes) != 0 || len(s.windows) != 0 {
		t.Fatalf("shell mode must not use OS notifications or windows: %+v", s)
	}
}

func TestHeadlessPrintsRequests(t *testing.T) {
	e := newTestEnv(t, ModeHeadless)
	push(e.a, snap(transfer.Incoming, protocol.KindFiles, transfer.StatePending), "")
	eventually(t, "printed request", func() bool { return strings.Contains(e.out.String(), "chimeralink accept "+testXferID[:8]) })
	out := e.out.String()
	if !strings.Contains(out, "Gaming PC wants to send you Photos (12 files) (1.0 MB). Verification code: 482 913") ||
		!strings.Contains(out, "chimeralink decline "+testXferID[:8]) {
		t.Fatalf("output = %q", out)
	}
}

func TestEventQueueCoalescesProgress(t *testing.T) {
	var q eventQueue
	q.init()
	p := func(id string, done int64) queuedEvent {
		return queuedEvent{ev: transfer.Event{Transfer: transfer.Snapshot{ID: id, DoneBytes: done}, Progress: true}}
	}
	q.push(p("a", 1))
	q.push(p("b", 1))
	q.push(p("a", 2))
	q.push(queuedEvent{ev: transfer.Event{Transfer: transfer.Snapshot{ID: "a", State: transfer.StateDone}}})
	q.push(p("a", 3))
	items := q.drain()
	if len(items) != 4 || items[0].ev.Transfer.DoneBytes != 2 || items[3].ev.Transfer.DoneBytes != 3 {
		t.Fatalf("queue = %+v", items)
	}
}

func TestShellReadyAndStdinEOF(t *testing.T) {
	pr, pw := io.Pipe()
	e := newTestEnv(t, ModeShell, func(o *Options, _ *fakeSys) { o.Stdin = pr })
	done := make(chan error, 1)
	go func() { done <- e.a.Run(context.Background()) }()
	eventually(t, "ready", func() bool { return strings.Contains(e.out.String(), `"type":"ready"`) })
	line := strings.SplitN(e.out.String(), "\n", 2)[0]
	var ready shellReady
	if err := json.Unmarshal([]byte(strings.TrimPrefix(line, shellPrefix)), &ready); err != nil {
		t.Fatalf("ready line %q: %v", line, err)
	}
	if ready.Port != e.a.uiPort || ready.Token != e.a.token || ready.URL != e.a.UIURL() {
		t.Fatalf("ready = %+v", ready)
	}
	_ = pw.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("core did not exit after stdin EOF")
	}
	if _, err := os.Stat(filepath.Join(e.dir, runtimeFileName)); !os.IsNotExist(err) {
		t.Fatal("runtime.json not removed on exit")
	}
}

func TestSSEPingAndSlowClient(t *testing.T) {
	old := ssePingOverride
	ssePingOverride = 30 * time.Millisecond
	t.Cleanup(func() { ssePingOverride = old })
	e := newTestEnv(t, ModeHeadless)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := e.openEvents(ctx)
	if name, _, err := events.next(); err != nil || name != "hello" {
		t.Fatalf("first = %q %v", name, err)
	}
	if name, data, err := events.next(); err != nil || name != "" || data != ": ping" {
		t.Fatalf("expected ping comment, got %q %q %v", name, data, err)
	}

	// A subscriber that never reads is dropped instead of blocking publishers, while
	// the HTTP stream, which keeps reading, stays. (The burst pauses briefly between
	// batches so the reading stream can keep up on slow or busy machines.)
	go func() {
		for {
			if _, _, err := events.next(); err != nil {
				return
			}
		}
	}()
	c := e.a.hub.subscribe(false)
	for i := range sseClientBuffer + 10 {
		e.a.hub.publish("test", map[string]int{"n": 1})
		if i%32 == 31 {
			time.Sleep(5 * time.Millisecond)
		}
	}
	select {
	case <-c.done:
	default:
		t.Fatal("slow client not dropped")
	}
	if n := e.a.hub.clientCount(); n != 1 {
		t.Fatalf("client count = %d, want 1 (the HTTP stream)", n)
	}
}

func TestLocalClientEvents(t *testing.T) {
	e := newTestEnv(t, ModeHeadless)
	c := NewLocalClient(e.a.uiPort, e.a.token)
	defer c.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var names []string
	err := c.Events(ctx, func(name string, data []byte) error {
		names = append(names, name)
		switch name {
		case "hello":
			var st State
			if err := json.Unmarshal(data, &st); err != nil || st.Self.ID != testSelfID {
				t.Errorf("hello = %s (%v)", data, err)
			}
			go e.a.show() // headless: only logs; then quit to end the stream
			go func() { time.Sleep(20 * time.Millisecond); e.a.hub.publish("attention", attention{Reason: "x"}) }()
		case "attention":
			return io.EOF
		}
		return nil
	})
	if err != io.EOF || !slices.Equal(names, []string{"hello", "attention"}) {
		t.Fatalf("events = %v, err = %v", names, err)
	}
}

func TestRotatingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.log")
	r, err := openRotating(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Repeat("x", 39) + "\n"
	for range 6 {
		if _, err := r.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	_ = r.Close()
	cur, _ := os.ReadFile(path)
	old, _ := os.ReadFile(path + ".1")
	if len(cur) == 0 || len(cur) > 100 || len(old) == 0 || len(old) > 100 {
		t.Fatalf("sizes: current %d, rotated %d", len(cur), len(old))
	}
	if _, err := r.Write([]byte("x")); err == nil {
		t.Fatal("write after close must fail")
	}
}
