package transfer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"chimeralink/internal/protocol"
)

// (a) Trusted auto-accept of two files and a folder with nested and empty folders.
func TestTrustedAutoAcceptFilesAndFolder(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)

	src := filepath.Join(a.root, "src")
	t1 := time.Date(2020, 1, 2, 3, 4, 5, 678e6, time.UTC)
	f1 := writeTestFile(t, filepath.Join(src, "f1.txt"), randBytes(t, 100_000), 0o644, t1)
	f2 := writeTestFile(t, filepath.Join(src, "f2.bin"), randBytes(t, 1<<20+123), 0o644, t1.Add(time.Hour))
	proj := filepath.Join(src, "Proj")
	writeTestFile(t, filepath.Join(proj, "sub", "deep.txt"), []byte("deep"), 0o644, t1.Add(2*time.Hour))
	writeTestFile(t, filepath.Join(proj, "zero.txt"), nil, 0o644, t1.Add(3*time.Hour))
	writeTestFile(t, filepath.Join(proj, "run.sh"), []byte("#!/bin/sh\necho hi\n"), 0o755, t1.Add(4*time.Hour))
	if err := os.Mkdir(filepath.Join(proj, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	for i, d := range []string{filepath.Join(proj, "empty"), filepath.Join(proj, "sub"), proj} {
		mt := t1.Add(time.Duration(10+i) * time.Hour)
		if err := os.Chtimes(d, mt, mt); err != nil {
			t.Fatal(err)
		}
	}

	id, err := a.m.SendPaths(b.id.ID, []string{f1, f2, proj})
	if err != nil {
		t.Fatal(err)
	}
	sa := a.waitTerminal(t, id)
	sb := b.waitTerminal(t, id)
	if sa.State != StateDone || sb.State != StateDone {
		t.Fatalf("sender %s (%s), receiver %s (%s)", sa.State, sa.Reason, sb.State, sb.Reason)
	}
	assertSameTree(t, f1, filepath.Join(b.dl, "f1.txt"))
	assertSameTree(t, f2, filepath.Join(b.dl, "f2.bin"))
	assertSameTree(t, proj, filepath.Join(b.dl, "Proj"))
	if _, err := os.Lstat(filepath.Join(b.dl, partialDirName)); !os.IsNotExist(err) {
		t.Errorf("partial folder left behind: %v", err)
	}

	total := int64(100_000 + 1<<20 + 123 + 4 + len("#!/bin/sh\necho hi\n"))
	for _, s := range []Snapshot{sa, sb} {
		if s.FileCount != 5 || s.TotalBytes != total || s.DoneBytes != total || len(s.Items) != 3 {
			t.Errorf("%s snapshot: files %d total %d done %d items %+v", s.Direction, s.FileCount, s.TotalBytes, s.DoneBytes, s.Items)
		}
		if s.VerifyCode != "" || s.FinishedAt == nil { // accepted at once: no verification code
			t.Errorf("%s snapshot: verify %q finished %v", s.Direction, s.VerifyCode, s.FinishedAt)
		}
	}
	if !sb.AutoAccepted || !sb.Trusted || sb.Peer.ID != a.id.ID || sb.Peer.Name != "Alpha" || sb.Direction != Incoming {
		t.Errorf("receiver snapshot %+v", sb)
	}
	wantSaved := []string{filepath.Join(b.dl, "f1.txt"), filepath.Join(b.dl, "f2.bin"), filepath.Join(b.dl, "Proj")}
	if !slices.Equal(sb.SavedPaths, wantSaved) {
		t.Errorf("SavedPaths = %q, want %q", sb.SavedPaths, wantSaved)
	}
	if want := (protocol.ItemSummary{Name: "Proj", Size: 4 + int64(len("#!/bin/sh\necho hi\n")), Dir: true, Files: 3}); sb.Items[2] != want {
		t.Errorf("Items[2] = %+v, want %+v", sb.Items[2], want)
	}

	// Events: created → … → done, in order, nothing after the terminal event.
	b.waitEventState(t, id, StateDone)
	a.waitEventState(t, id, StateDone)
	time.Sleep(300 * time.Millisecond)
	checkEvents(t, a.eventsFor(id), []State{StatePreparing, StateWaiting, StateTransferring, StateDone})
	checkEvents(t, b.eventsFor(id), []State{StateTransferring, StateDone})
}

// checkEvents verifies the sequence of state-changing events and that progress
// events never follow a terminal one.
func checkEvents(t *testing.T, evs []Event, want []State) {
	t.Helper()
	var states []State
	prev := State("")
	for i, ev := range evs {
		if ev.Progress {
			if ev.Transfer.State != StateTransferring {
				t.Errorf("progress event %d in state %s", i, ev.Transfer.State)
			}
			continue
		}
		if ev.PrevState != prev {
			t.Errorf("event %d: PrevState %q, want %q", i, ev.PrevState, prev)
		}
		prev = ev.Transfer.State
		states = append(states, ev.Transfer.State)
	}
	if !slices.Equal(states, want) {
		t.Errorf("states %v, want %v", states, want)
	}
	if len(evs) > 0 && !evs[len(evs)-1].Transfer.State.Terminal() {
		t.Errorf("last event is %s", evs[len(evs)-1].Transfer.State)
	}
}

// (b) Untrusted sender: pending → Accept(trust) → done, and the sender is trusted.
func TestAcceptAndTrust(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	f := writeTestFile(t, filepath.Join(a.root, "hello.txt"), []byte("hello"), 0o644, time.Time{})
	id, err := a.m.SendPaths(b.id.ID, []string{f})
	if err != nil {
		t.Fatal(err)
	}
	sb := b.waitState(t, id, StatePending)
	if sb.Trusted || sb.AutoAccepted || len(sb.Items) != 1 || sb.Items[0].Name != "hello.txt" || sb.TotalBytes != 5 {
		t.Errorf("pending snapshot %+v", sb)
	}
	// Both show the transfer's verification code (how it is made:
	// TestVerificationCodeBothSides).
	sa := a.waitCode(t, id)
	if sa.VerifyCode != sb.VerifyCode || len(sb.VerifyCode) != 7 || sa.State != StateWaiting {
		t.Errorf("verify codes %q / %q (sender %s)", sa.VerifyCode, sb.VerifyCode, sa.State)
	}
	if b.m.PendingCount() != 1 || a.m.ActiveCount() != 1 {
		t.Errorf("pending %d, active %d", b.m.PendingCount(), a.m.ActiveCount())
	}
	if err := b.m.Accept(id, true); err != nil {
		t.Fatal(err)
	}
	if s := a.waitTerminal(t, id); s.State != StateDone {
		t.Fatalf("sender: %s %s", s.State, s.Reason)
	}
	if s := b.waitTerminal(t, id); s.State != StateDone || s.AutoAccepted {
		t.Fatalf("receiver: %+v", s)
	}
	if got, _ := os.ReadFile(filepath.Join(b.dl, "hello.txt")); string(got) != "hello" {
		t.Errorf("received %q", got)
	}
	b.pol.mu.Lock()
	log := slices.Clone(b.pol.trustLog)
	b.pol.mu.Unlock()
	if len(log) != 1 || log[0].ID != a.id.ID || log[0].Name != "Alpha" || !b.pol.IsTrusted(a.id.ID) {
		t.Errorf("Trust calls: %+v", log)
	}
	if err := b.m.Accept(id, false); !errors.Is(err, ErrBadState) {
		t.Errorf("second Accept: %v", err)
	}
	if err := b.m.Accept(protocol.NewID(), false); !errors.Is(err, ErrNotFound) {
		t.Errorf("Accept(unknown): %v", err)
	}
	if b.m.PendingCount() != 0 || a.m.ActiveCount() != 0 {
		t.Errorf("pending %d, active %d", b.m.PendingCount(), a.m.ActiveCount())
	}
}

// (c) Decline.
func TestDecline(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	f := writeTestFile(t, filepath.Join(a.root, "x.txt"), []byte("x"), 0o644, time.Time{})
	id, err := a.m.SendPaths(b.id.ID, []string{f})
	if err != nil {
		t.Fatal(err)
	}
	b.waitState(t, id, StatePending)
	if err := b.m.Decline(id); err != nil {
		t.Fatal(err)
	}
	sa := a.waitTerminal(t, id)
	if sa.State != StateDeclined || sa.Reason != "Declined by Bravo" {
		t.Errorf("sender: %s %q", sa.State, sa.Reason)
	}
	if sb, _ := b.m.Get(id); sb.State != StateDeclined {
		t.Errorf("receiver: %s", sb.State)
	}
	if err := b.m.Decline(id); !errors.Is(err, ErrBadState) {
		t.Errorf("second Decline: %v", err)
	}
	if names := listDir(t, b.dl); len(names) != 0 {
		t.Errorf("download folder: %q", names)
	}
}

// (d) The receiver cancels in the middle of a 64 MiB file.
func TestReceiverCancelMidTransfer(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	b.m.recvChunkHook = func() { time.Sleep(2 * time.Millisecond) } // keep it in flight
	big := writeTestFile(t, filepath.Join(a.root, "big.bin"), bytes.Repeat([]byte("0123456789abcdef"), 4<<20), 0o644, time.Time{})
	id, err := a.m.SendPaths(b.id.ID, []string{big})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 20*time.Second, "receiving started", func() bool {
		s, ok := b.m.Get(id)
		return ok && s.DoneBytes > 0
	})
	if err := b.m.Cancel(id); err != nil {
		t.Fatal(err)
	}
	if sb, _ := b.m.Get(id); sb.State != StateCancelled || sb.DoneBytes >= sb.TotalBytes {
		t.Errorf("receiver: %s, %d/%d", sb.State, sb.DoneBytes, sb.TotalBytes)
	}
	sa := a.waitTerminal(t, id)
	if (sa.State != StateCancelled && sa.State != StateFailed) || sa.Reason == "" {
		t.Errorf("sender: %s %q", sa.State, sa.Reason)
	}
	if sa.Reason != "Cancelled by Bravo" && sa.Reason != reasonInterrupted {
		t.Errorf("sender reason %q", sa.Reason)
	}
	noGoErrors(t, sa.Reason)
	b.noPartialDir(t)
	if names := listDir(t, b.dl); len(names) != 0 {
		t.Errorf("download folder: %q", names)
	}
	if err := b.m.Cancel(id); !errors.Is(err, ErrBadState) {
		t.Errorf("second Cancel: %v", err)
	}
}

// (e) The sender cancels while the receiver's prompt is open.
func TestSenderCancelWhileWaiting(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	f := writeTestFile(t, filepath.Join(a.root, "x.txt"), []byte("x"), 0o644, time.Time{})
	id, err := a.m.SendPaths(b.id.ID, []string{f})
	if err != nil {
		t.Fatal(err)
	}
	b.waitState(t, id, StatePending)
	start := time.Now()
	if err := a.m.Cancel(id); err != nil {
		t.Fatal(err)
	}
	if sa, _ := a.m.Get(id); sa.State != StateCancelled || sa.Reason != "" {
		t.Errorf("sender: %s %q", sa.State, sa.Reason)
	}
	sb := b.waitTerminal(t, id)
	if sb.State != StateCancelled || sb.Reason != "Cancelled by Alpha" {
		t.Errorf("receiver: %s %q", sb.State, sb.Reason)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("receiver noticed after %v", d)
	}
	if err := b.m.Accept(id, false); !errors.Is(err, ErrBadState) {
		t.Errorf("Accept after cancel: %v", err)
	}
}

// (f) Text transfers, auto-accepted and prompted.
func TestTextTransfer(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	text := "  hello 👋 https://example.com/x?y=1\nsecond line  "

	b.trust(a)
	id, err := a.m.SendText(b.id.ID, text)
	if err != nil {
		t.Fatal(err)
	}
	sa, sb := a.waitTerminal(t, id), b.waitTerminal(t, id)
	if sa.State != StateDone || sb.State != StateDone || sb.Text != text || sa.Text != text || sb.Kind != protocol.KindText {
		t.Fatalf("sender %s, receiver %s %q", sa.State, sb.State, sb.Text)
	}
	if sb.TotalBytes != int64(len(text)) || sb.DoneBytes != sb.TotalBytes || sb.FileCount != 0 || sb.Items == nil {
		t.Errorf("receiver snapshot %+v", sb)
	}
	js, _ := json.Marshal(sb)
	if !bytes.Contains(js, []byte(`"items":[]`)) {
		t.Errorf("items must be [] in JSON: %s", js)
	}

	// Untrusted: the text stays hidden until accepted.
	b.pol.set(func(p *fakePolicy) { p.trusted = map[string]bool{} })
	id, err = a.m.SendText(b.id.ID, "secret")
	if err != nil {
		t.Fatal(err)
	}
	if s := b.waitState(t, id, StatePending); s.Text != "" {
		t.Errorf("pending text leaked: %q", s.Text)
	}
	if err := b.m.Accept(id, false); err != nil {
		t.Fatal(err)
	}
	if s := b.waitTerminal(t, id); s.State != StateDone || s.Text != "secret" {
		t.Errorf("receiver: %s %q", s.State, s.Text)
	}
	if s := a.waitTerminal(t, id); s.State != StateDone {
		t.Errorf("sender: %s %q", s.State, s.Reason)
	}

	if _, err := a.m.SendText(b.id.ID, " \n\t "); !errors.Is(err, ErrNothingToSend) {
		t.Errorf("blank text: %v", err)
	}
	if _, err := a.m.SendText(b.id.ID, strings.Repeat("x", protocol.MaxTextBytes+1)); err == nil {
		t.Error("oversized text accepted")
	}
}

// (g) Name collisions in the download folder become "name (1).ext".
func TestNameCollision(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	writeTestFile(t, filepath.Join(b.dl, "a.txt"), []byte("old"), 0o644, time.Time{})
	writeTestFile(t, filepath.Join(b.dl, "Docs", "keep.txt"), []byte("keep"), 0o644, time.Time{})
	f := writeTestFile(t, filepath.Join(a.root, "a.txt"), []byte("new"), 0o644, time.Time{})
	docs := filepath.Join(a.root, "Docs")
	writeTestFile(t, filepath.Join(docs, "n.txt"), []byte("n"), 0o644, time.Time{})

	id, err := a.m.SendPaths(b.id.ID, []string{f, docs})
	if err != nil {
		t.Fatal(err)
	}
	sb := b.waitTerminal(t, id)
	want := []string{filepath.Join(b.dl, "a (1).txt"), filepath.Join(b.dl, "Docs (1)")}
	if sb.State != StateDone || !slices.Equal(sb.SavedPaths, want) {
		t.Fatalf("receiver: %s %q", sb.State, sb.SavedPaths)
	}
	for p, content := range map[string]string{
		"a.txt": "old", "a (1).txt": "new", "Docs/keep.txt": "keep", "Docs (1)/n.txt": "n",
	} {
		if got, err := os.ReadFile(filepath.Join(b.dl, filepath.FromSlash(p))); err != nil || string(got) != content {
			t.Errorf("%s = %q, %v; want %q", p, got, err, content)
		}
	}
}

func validOffer(from *node, files []protocol.FileEntry) protocol.Offer {
	var total int64
	for _, f := range files {
		total += f.Size
	}
	return protocol.Offer{TransferID: protocol.NewID(), Sender: from.info(), Kind: protocol.KindFiles, Files: files, TotalSize: total}
}

// (h) A hostile manifest is rejected with 400 before anything is created.
func TestRawOfferWithTraversalPath(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	for _, p := range []string{"../evil", "a/../../evil", "/etc/passwd", "C:/Windows/x", `a\..\b`, "a//b", "./x", ""} {
		offer := validOffer(a, []protocol.FileEntry{{Path: p, Size: 3}})
		code, body := rawPost(t, a, b, protocol.PathTransfers, offer)
		if code != http.StatusBadRequest {
			t.Errorf("path %q: HTTP %d %s", p, code, body)
		}
		var resp protocol.OfferResponse
		if err := json.Unmarshal(body, &resp); err != nil || resp.Status != protocol.StatusError {
			t.Errorf("path %q: body %s", p, body)
		}
	}
	// Other invalid offers.
	bad := []protocol.Offer{
		func() protocol.Offer {
			o := validOffer(a, []protocol.FileEntry{{Path: "x", Size: 3}})
			o.TotalSize = 4
			return o
		}(),
		func() protocol.Offer {
			o := validOffer(a, []protocol.FileEntry{{Path: "x", Size: -1}})
			o.TotalSize = -1
			return o
		}(),
		func() protocol.Offer {
			o := validOffer(a, []protocol.FileEntry{{Path: "d", Dir: true, Size: 2}})
			return o
		}(),
		func() protocol.Offer {
			o := validOffer(a, []protocol.FileEntry{{Path: "x", Size: 1}})
			o.TransferID = "XYZ"
			return o
		}(),
		func() protocol.Offer { o := validOffer(a, nil); return o }(),
		func() protocol.Offer { o := validOffer(a, []protocol.FileEntry{{Path: "x"}}); o.Text = "hi"; return o }(),
		func() protocol.Offer { o := validOffer(a, []protocol.FileEntry{{Path: "x"}}); o.Kind = "zip"; return o }(),
		{TransferID: protocol.NewID(), Sender: a.info(), Kind: protocol.KindText, Text: "   "},
		{TransferID: protocol.NewID(), Sender: a.info(), Kind: protocol.KindText, Text: "hi", Files: []protocol.FileEntry{{Path: "x"}}},
		{TransferID: protocol.NewID(), Sender: a.info(), Kind: protocol.KindText, Text: strings.Repeat("x", protocol.MaxTextBytes+1)},
	}
	for i, o := range bad {
		if code, body := rawPost(t, a, b, protocol.PathTransfers, o); code != http.StatusBadRequest {
			t.Errorf("bad offer %d: HTTP %d %s", i, code, body)
		}
	}
	if n := len(b.m.List()); n != 0 {
		t.Errorf("receiver recorded %d transfers", n)
	}
	if names := listDir(t, b.dl); len(names) != 0 {
		t.Errorf("download folder: %q", names)
	}
}

// (i) offer.sender.id must be the TLS client fingerprint.
func TestRawOfferSenderMismatch(t *testing.T) {
	tn := newNet(t)
	a, b, c := tn.add("Alpha"), tn.add("Bravo"), tn.add("Charlie")
	b.trust(c)
	offer := validOffer(c, []protocol.FileEntry{{Path: "x.txt", Size: 1}}) // claims to be Charlie…
	code, body := rawPost(t, a, b, protocol.PathTransfers, offer)          // …but presents Alpha's key
	if code != http.StatusForbidden {
		t.Errorf("HTTP %d %s, want 403", code, body)
	}
	if n := len(b.m.List()); n != 0 {
		t.Errorf("receiver recorded %d transfers", n)
	}
}

// (j) Browser uploads: manifest first, bytes supplied (out of order) later.
func TestSendBrowser(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	mt := time.Date(2022, 5, 6, 7, 8, 9, 0, time.UTC).UnixMilli()
	big := randBytes(t, 300_000)
	files := []protocol.FileEntry{
		{Path: "Web", Dir: true},
		{Path: "Web/a.txt", Size: 5, ModTime: mt},
		{Path: "Web/empty.txt"},
		{Path: "Web/b.bin", Size: int64(len(big))},
		{Path: "top.txt", Size: 3},
	}
	id, err := a.m.SendBrowser(b.id.ID, files)
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := a.m.Get(id); !s.BrowserUpload || s.FileCount != 4 || s.TotalBytes != int64(8+len(big)) {
		t.Errorf("sender snapshot %+v", s)
	}
	for _, idx := range []int{0, 2, 99, -1} {
		if err := a.m.SupplyBrowserFile(context.Background(), id, idx, strings.NewReader("")); !errors.Is(err, ErrBadState) {
			t.Errorf("SupplyBrowserFile(%d): %v", idx, err)
		}
	}
	contents := map[int][]byte{1: []byte("hello"), 3: big, 4: []byte("xyz")}
	var wg sync.WaitGroup
	errs := make(chan error, len(contents))
	for _, idx := range []int{4, 3, 1} { // reverse order: each waits for its turn
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- a.m.SupplyBrowserFile(context.Background(), id, idx, bytes.NewReader(contents[idx]))
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("SupplyBrowserFile: %v", err)
		}
	}
	if s := a.waitTerminal(t, id); s.State != StateDone {
		t.Fatalf("sender: %s %q", s.State, s.Reason)
	}
	if s := b.waitTerminal(t, id); s.State != StateDone {
		t.Fatalf("receiver: %s %q", s.State, s.Reason)
	}
	for rel, want := range map[string][]byte{"Web/a.txt": []byte("hello"), "Web/empty.txt": {}, "Web/b.bin": big, "top.txt": []byte("xyz")} {
		got, err := os.ReadFile(filepath.Join(b.dl, filepath.FromSlash(rel)))
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: %d bytes, %v", rel, len(got), err)
		}
	}
	if fi, err := os.Stat(filepath.Join(b.dl, "Web", "a.txt")); err != nil || fi.ModTime().UnixMilli() != mt {
		t.Errorf("mtime not applied: %v", err)
	}
	if err := a.m.SupplyBrowserFile(context.Background(), id, 1, strings.NewReader("hello")); !errors.Is(err, ErrBadState) {
		t.Errorf("supply after done: %v", err)
	}
	if _, err := a.m.SendBrowser(b.id.ID, []protocol.FileEntry{{Path: "../x", Size: 1}}); err == nil {
		t.Error("SendBrowser accepted a traversal path")
	}
	if _, err := a.m.SendBrowser(b.id.ID, nil); !errors.Is(err, ErrNothingToSend) {
		t.Errorf("SendBrowser(nil): %v", err)
	}
}

// A browser upload whose bytes never come fails with a friendly reason, and the
// receiver is told.
func TestSendBrowserStarved(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	a.m.supplyTimeout = 300 * time.Millisecond
	id, err := a.m.SendBrowser(b.id.ID, []protocol.FileEntry{{Path: "a.txt", Size: 5}, {Path: "b.txt", Size: 5}})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.m.SupplyBrowserFile(context.Background(), id, 0, strings.NewReader("hello")); err != nil {
		t.Fatal(err)
	}
	sa := a.waitTerminal(t, id)
	if sa.State != StateFailed || sa.Reason != reasonBrowserStopped {
		t.Errorf("sender: %s %q", sa.State, sa.Reason)
	}
	if sb := b.waitTerminal(t, id); sb.State == StateDone {
		t.Errorf("receiver: %s", sb.State)
	}
	b.noPartialDir(t)
	if names := listDir(t, b.dl); len(names) != 0 {
		t.Errorf("download folder: %q", names)
	}
	if err := a.m.SupplyBrowserFile(context.Background(), id, 1, strings.NewReader("hello")); !errors.Is(err, ErrBadState) {
		t.Errorf("late supply: %v", err)
	}
}

// (k) Receive modes "off" and "trusted".
func TestReceiveModes(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	f := writeTestFile(t, filepath.Join(a.root, "x.txt"), []byte("x"), 0o644, time.Time{})
	b.trust(a)
	b.pol.set(func(p *fakePolicy) { p.mode = protocol.ReceiveOff })
	id, err := a.m.SendPaths(b.id.ID, []string{f})
	if err != nil {
		t.Fatal(err)
	}
	if s := a.waitTerminal(t, id); s.State != StateDeclined || s.Reason != "Bravo is not receiving files right now" {
		t.Errorf("mode off: %s %q", s.State, s.Reason)
	}
	b.pol.set(func(p *fakePolicy) { p.mode = protocol.ReceiveTrusted; p.trusted = map[string]bool{} })
	id, err = a.m.SendText(b.id.ID, "hi")
	if err != nil {
		t.Fatal(err)
	}
	if s := a.waitTerminal(t, id); s.State != StateDeclined || s.Reason != "Bravo only accepts from trusted devices" {
		t.Errorf("mode trusted: %s %q", s.State, s.Reason)
	}
	// Trusted-only mode still auto-accepts trusted devices.
	b.trust(a)
	id, err = a.m.SendPaths(b.id.ID, []string{f})
	if err != nil {
		t.Fatal(err)
	}
	if s := a.waitTerminal(t, id); s.State != StateDone {
		t.Errorf("trusted in trusted mode: %s %q", s.State, s.Reason)
	}
	if n := len(b.m.List()); n != 1 {
		t.Errorf("receiver recorded %d transfers, want 1", n)
	}
}

// (l) Several transfers at once, in both directions.
func TestConcurrentTransfers(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	a.trust(b)
	b.trust(a)
	type job struct {
		from, to *node
		path     string
	}
	var jobs []job
	for i, from := range []*node{a, a, b} {
		to := b
		if from == b {
			to = a
		}
		p := writeTestFile(t, filepath.Join(from.root, "out", strings.Repeat("f", i+1)+".bin"), randBytes(t, 2<<20), 0o644, time.Time{})
		jobs = append(jobs, job{from, to, p})
	}
	ids := make([]string, len(jobs))
	for i, j := range jobs {
		id, err := j.from.m.SendPaths(j.to.id.ID, []string{j.path})
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = id
	}
	for i, j := range jobs {
		if s := j.from.waitTerminal(t, ids[i]); s.State != StateDone {
			t.Errorf("job %d sender: %s %q", i, s.State, s.Reason)
		}
		if s := j.to.waitTerminal(t, ids[i]); s.State != StateDone {
			t.Errorf("job %d receiver: %s %q", i, s.State, s.Reason)
		}
		want, _ := os.ReadFile(j.path)
		got, _ := os.ReadFile(filepath.Join(j.to.dl, filepath.Base(j.path)))
		if !bytes.Equal(got, want) {
			t.Errorf("job %d: content differs", i)
		}
	}
}

// (m) Uploads need the token from the accept response, from the same device.
func TestUploadTokenChecks(t *testing.T) {
	tn := newNet(t)
	a, b, c := tn.add("Alpha"), tn.add("Bravo"), tn.add("Charlie")
	b.trust(a)
	ctx := context.Background()
	addr := "127.0.0.1:" + strconv.Itoa(b.port)
	offer := validOffer(a, []protocol.FileEntry{{Path: "x.txt", Size: 5}})
	resp, err := a.client.Offer(ctx, addr, b.id.ID, &offer)
	if err != nil || resp.Status != protocol.StatusAccepted || resp.Token == "" {
		t.Fatalf("offer: %+v, %v", resp, err)
	}
	up, err := a.client.Upload(ctx, addr, b.id.ID, offer.TransferID, "wrong-token", strings.NewReader("hello"), 5)
	if err != nil || up.Status != protocol.StatusError || up.Reason != "invalid upload token" {
		t.Errorf("wrong token: %+v, %v", up, err)
	}
	up, err = c.client.Upload(ctx, addr, b.id.ID, offer.TransferID, resp.Token, strings.NewReader("hello"), 5)
	if err != nil || up.Status != protocol.StatusError {
		t.Errorf("other device with the right token: %+v, %v", up, err)
	}
	up, err = a.client.Upload(ctx, addr, b.id.ID, offer.TransferID, resp.Token, strings.NewReader("hell"), 4)
	if err != nil || up.Status != protocol.StatusFailed {
		t.Errorf("wrong size: %+v, %v", up, err)
	}
	if s := b.waitTerminal(t, offer.TransferID); s.State != StateFailed {
		t.Errorf("after a wrong-size upload: %s", s.State)
	}

	// A fresh offer, uploaded correctly once; a second upload is refused.
	offer = validOffer(a, []protocol.FileEntry{{Path: "x.txt", Size: 5}})
	resp, err = a.client.Offer(ctx, addr, b.id.ID, &offer)
	if err != nil || resp.Status != protocol.StatusAccepted {
		t.Fatalf("offer: %+v, %v", resp, err)
	}
	up, err = a.client.Upload(ctx, addr, b.id.ID, offer.TransferID, resp.Token, strings.NewReader("hello"), 5)
	if err != nil || up.Status != protocol.StatusDone || up.Received != 1 {
		t.Fatalf("upload: %+v, %v", up, err)
	}
	up, err = a.client.Upload(ctx, addr, b.id.ID, offer.TransferID, resp.Token, strings.NewReader("hello"), 5)
	if err != nil || up.Status == protocol.StatusDone {
		t.Errorf("second upload: %+v, %v", up, err)
	}
	st, err := a.client.Status(ctx, addr, b.id.ID, offer.TransferID)
	if err != nil || st.Status != protocol.StatusDone || st.DoneBytes != 5 {
		t.Errorf("status: %+v, %v", st, err)
	}
	if _, err := c.client.Status(ctx, addr, b.id.ID, offer.TransferID); err == nil {
		t.Error("another device can read the status")
	}
	if got, _ := os.ReadFile(filepath.Join(b.dl, "x.txt")); string(got) != "hello" {
		t.Errorf("received %q", got)
	}
	// A duplicate transfer ID is refused.
	if _, err := a.client.Offer(ctx, addr, b.id.ID, &offer); err != nil {
		t.Errorf("duplicate offer transport error: %v", err)
	} else if code, _ := rawPost(t, a, b, protocol.PathTransfers, offer); code != http.StatusConflict {
		t.Errorf("duplicate offer: HTTP %d", code)
	}
}

// Decision timeout: the offer is declined with "No response".
func TestDecisionTimeout(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.m.decisionTimeout = 300 * time.Millisecond
	id, err := a.m.SendText(b.id.ID, "anyone there?")
	if err != nil {
		t.Fatal(err)
	}
	if s := a.waitTerminal(t, id); s.State != StateDeclined || s.Reason != "No response from Bravo" {
		t.Errorf("sender: %s %q", s.State, s.Reason)
	}
	if s := b.waitTerminal(t, id); s.State != StateDeclined || s.Reason != "No response" {
		t.Errorf("receiver: %s %q", s.State, s.Reason)
	}
}

// At most two pending prompts per sender.
func TestBusy(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	var ids []string
	for i := range 3 {
		id, err := a.m.SendText(b.id.ID, "msg "+strconv.Itoa(i))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		if i < 2 {
			b.waitState(t, id, StatePending)
		}
	}
	if s := a.waitTerminal(t, ids[2]); s.State != StateDeclined || s.Reason != "Bravo is busy - try again in a moment" {
		t.Errorf("third offer: %s %q", s.State, s.Reason)
	}
	if b.m.PendingCount() != 2 {
		t.Errorf("pending %d", b.m.PendingCount())
	}
	for _, id := range ids[:2] {
		if err := b.m.Cancel(id); err != nil {
			t.Error(err)
		}
		if s := a.waitTerminal(t, id); s.State != StateCancelled || s.Reason != "Cancelled by Bravo" {
			t.Errorf("sender after receiver cancel: %s %q", s.State, s.Reason)
		}
	}
}

// The upload must start within the start timeout after acceptance.
func TestSenderNeverStarted(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	b.m.startTimeout = 200 * time.Millisecond
	addr := "127.0.0.1:" + strconv.Itoa(b.port)
	offer := validOffer(a, []protocol.FileEntry{{Path: "x.txt", Size: 5}})
	resp, err := a.client.Offer(context.Background(), addr, b.id.ID, &offer)
	if err != nil || resp.Status != protocol.StatusAccepted {
		t.Fatalf("offer: %+v, %v", resp, err)
	}
	if s := b.waitTerminal(t, offer.TransferID); s.State != StateFailed || s.Reason != reasonNeverStarted {
		t.Errorf("receiver: %s %q", s.State, s.Reason)
	}
	up, err := a.client.Upload(context.Background(), addr, b.id.ID, offer.TransferID, resp.Token, strings.NewReader("hello"), 5)
	if err != nil || up.Status != protocol.StatusFailed {
		t.Errorf("late upload: %+v, %v", up, err)
	}
}

// Unreachable addresses are skipped; with none left the reason is friendly.
func TestUnreachableAndFallbackAddress(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := ln.Addr().String()
	ln.Close()
	live := "127.0.0.1:" + strconv.Itoa(b.port)

	b.setAddrs(dead, live)
	id, err := a.m.SendText(b.id.ID, "via the second address")
	if err != nil {
		t.Fatal(err)
	}
	if s := a.waitTerminal(t, id); s.State != StateDone {
		t.Errorf("fallback: %s %q", s.State, s.Reason)
	}

	b.setAddrs(dead)
	id, err = a.m.SendText(b.id.ID, "nobody home")
	if err != nil {
		t.Fatal(err)
	}
	s := a.waitTerminal(t, id)
	if s.State != StateFailed || s.Reason != reasonUnreachable("Bravo") {
		t.Errorf("unreachable: %s %q", s.State, s.Reason)
	}
	noGoErrors(t, s.Reason)

	if _, err := a.m.SendPaths(protocol.NewID()+protocol.NewID(), []string{"x"}); !errors.Is(err, ErrUnknownPeer) {
		t.Errorf("unknown peer: %v", err)
	}
	if _, err := a.m.SendPaths(b.id.ID, nil); !errors.Is(err, ErrNothingToSend) {
		t.Errorf("no paths: %v", err)
	}
}

// A device answering with another key fails the security check.
func TestIdentityMismatch(t *testing.T) {
	tn := newNet(t)
	a, b, c := tn.add("Alpha"), tn.add("Bravo"), tn.add("Charlie")
	c.setAddrs("127.0.0.1:" + strconv.Itoa(b.port)) // Charlie's address now answers with Bravo's key
	id, err := a.m.SendText(c.id.ID, "for Charlie only")
	if err != nil {
		t.Fatal(err)
	}
	if s := a.waitTerminal(t, id); s.State != StateFailed || s.Reason != "Security check failed: Charlie's identity has changed." {
		t.Errorf("sender: %s %q", s.State, s.Reason)
	}
	if n := len(b.m.List()); n != 0 {
		t.Errorf("Bravo received %d transfers", n)
	}
}

// A file that shrinks between the offer and the upload fails the transfer.
func TestFileChangedWhileSending(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	f := writeTestFile(t, filepath.Join(a.root, "shrink.bin"), randBytes(t, 1<<20), 0o644, time.Time{})
	id, err := a.m.SendPaths(b.id.ID, []string{f})
	if err != nil {
		t.Fatal(err)
	}
	b.waitState(t, id, StatePending)
	if err := os.Truncate(f, 10); err != nil {
		t.Fatal(err)
	}
	if err := b.m.Accept(id, false); err != nil {
		t.Fatal(err)
	}
	if s := a.waitTerminal(t, id); s.State != StateFailed || s.Reason != "“shrink.bin” changed while sending" {
		t.Errorf("sender: %s %q", s.State, s.Reason)
	}
	if s := b.waitTerminal(t, id); s.State == StateDone {
		t.Errorf("receiver: %s", s.State)
	}
	b.noPartialDir(t)
	if names := listDir(t, b.dl); len(names) != 0 {
		t.Errorf("download folder: %q", names)
	}
}

// Missing sources fail while preparing, with a friendly reason.
func TestMissingSource(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	id, err := a.m.SendPaths(b.id.ID, []string{filepath.Join(a.root, "missing.txt")})
	if err != nil {
		t.Fatal(err)
	}
	if s := a.waitTerminal(t, id); s.State != StateFailed || s.Reason != "“missing.txt” was not found" {
		t.Errorf("sender: %s %q", s.State, s.Reason)
	}
}

// The receiver cannot write into its download folder.
func TestReceiverCannotWrite(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs unix permissions and a non-root user")
	}
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	if err := os.MkdirAll(b.dl, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(b.dl, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(b.dl, 0o755) })
	f := writeTestFile(t, filepath.Join(a.root, "x.txt"), []byte("x"), 0o644, time.Time{})
	id, err := a.m.SendPaths(b.id.ID, []string{f})
	if err != nil {
		t.Fatal(err)
	}
	if s := a.waitTerminal(t, id); s.State != StateFailed || s.Reason != "Bravo can't save files to its download folder" {
		t.Errorf("sender: %s %q", s.State, s.Reason)
	}
	if s := b.waitTerminal(t, id); s.State != StateFailed || s.Reason != "Can't write to the download folder" {
		t.Errorf("receiver: %s %q", s.State, s.Reason)
	}
}

// History survives a restart; unfinished entries come back as failed.
func TestHistory(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	long := strings.Repeat("é", 3000) // 6000 bytes
	id1, err := a.m.SendText(b.id.ID, long)
	if err != nil {
		t.Fatal(err)
	}
	f := writeTestFile(t, filepath.Join(a.root, "h.txt"), []byte("h"), 0o644, time.Time{})
	id2, err := a.m.SendPaths(b.id.ID, []string{f})
	if err != nil {
		t.Fatal(err)
	}
	a.waitState(t, id1, StateDone)
	a.waitState(t, id2, StateDone)
	b.waitState(t, id1, StateDone)
	b.waitState(t, id2, StateDone)

	reload := func(n *node) *Manager {
		m := NewManager(Options{Identity: n.id, HistoryFile: n.m.opts.HistoryFile, Policy: n.pol})
		t.Cleanup(m.Close)
		return m
	}
	m := reload(b)
	list := m.List()
	if len(list) != 2 || !list[0].CreatedAt.After(list[1].CreatedAt) && list[0].CreatedAt != list[1].CreatedAt {
		t.Fatalf("reloaded history (newest first): %d entries", len(list))
	}
	textEntry, ok1 := m.Get(id1)
	fileEntry, ok2 := m.Get(id2)
	if !ok1 || !ok2 {
		t.Fatalf("reloaded history lacks %s or %s", id1, id2)
	}
	if s := textEntry; s.State != StateDone || len(s.Text) > maxHistoryText || !strings.HasSuffix(s.Text, "…") || !strings.HasPrefix(long, strings.TrimSuffix(s.Text, "…")) {
		t.Errorf("text in history: %d bytes", len(s.Text))
	}
	if s := fileEntry; s.State != StateDone || len(s.SavedPaths) != 1 || s.Items == nil || s.Peer.Name != "Alpha" {
		t.Errorf("file entry in history: %+v", s)
	}
	if got, ok := b.m.Get(id1); !ok || got.Text != long {
		t.Error("the live snapshot must keep the full text")
	}

	// A history file with an unfinished entry (as written by an older crash).
	snaps := []Snapshot{{ID: protocol.NewID(), Direction: Incoming, Kind: protocol.KindFiles, State: StateTransferring,
		Peer: PeerRef{ID: a.id.ID, Name: "Alpha"}, CreatedAt: time.Now(), UpdatedAt: time.Now()}}
	data, _ := json.Marshal(snaps)
	path := filepath.Join(t.TempDir(), "history.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	m2 := NewManager(Options{Identity: a.id, HistoryFile: path})
	defer m2.Close()
	if l := m2.List(); len(l) != 1 || l[0].State != StateFailed || l[0].Reason != "Interrupted" || l[0].FinishedAt == nil || l[0].Items == nil {
		t.Errorf("unfinished entry: %+v", l)
	}

	b.m.ClearFinished()
	if n := len(b.m.List()); n != 0 {
		t.Errorf("after ClearFinished: %d", n)
	}
	if n := len(reload(b).List()); n != 0 {
		t.Errorf("history after ClearFinished: %d", n)
	}
}

// Close cancels everything in flight and refuses new work.
func TestClose(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	id, err := a.m.SendText(b.id.ID, "pending")
	if err != nil {
		t.Fatal(err)
	}
	b.waitState(t, id, StatePending)
	start := time.Now()
	a.m.Close()
	if d := time.Since(start); d > 3500*time.Millisecond {
		t.Errorf("Close took %v", d)
	}
	if s, _ := a.m.Get(id); s.State != StateCancelled {
		t.Errorf("sender after Close: %s", s.State)
	}
	if s := b.waitTerminal(t, id); s.State != StateCancelled {
		t.Errorf("receiver: %s %q", s.State, s.Reason)
	}
	if _, err := a.m.SendText(b.id.ID, "late"); err == nil {
		t.Error("SendText after Close succeeded")
	}
	a.m.Close() // idempotent
}

// Snapshots are deep copies.
func TestSnapshotsAreCopies(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	f := writeTestFile(t, filepath.Join(a.root, "c.txt"), []byte("c"), 0o644, time.Time{})
	id, err := a.m.SendPaths(b.id.ID, []string{f})
	if err != nil {
		t.Fatal(err)
	}
	s := b.waitState(t, id, StateDone)
	s.Items[0].Name = "mutated"
	s.SavedPaths[0] = "mutated"
	*s.FinishedAt = time.Time{}
	again, _ := b.m.Get(id)
	if again.Items[0].Name != "c.txt" || again.SavedPaths[0] == "mutated" || again.FinishedAt.IsZero() {
		t.Errorf("snapshot shares memory with the manager: %+v", again)
	}
}

// Names from the network are shown as they will be saved (no bidi tricks or
// control characters in prompts and notifications).
func TestPendingItemNamesAreSanitized(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	offer := validOffer(a, []protocol.FileEntry{{Path: "invoice\u202etxt.exe", Size: 1}, {Path: "con.txt", Size: 1}})
	done := make(chan int, 1)
	go func() {
		code, _ := rawPost(t, a, b, protocol.PathTransfers, offer)
		done <- code
	}()
	stop := make(chan struct{})
	defer close(stop)
	go revealOver(a.client, "127.0.0.1:"+strconv.Itoa(b.port), b.id.ID, a.id.ID, offer.TransferID, stop)
	s := b.waitState(t, offer.TransferID, StatePending)
	if len(s.Items) != 2 || s.Items[0].Name != "invoice_txt.exe" || s.Items[1].Name != "_con.txt" {
		t.Errorf("items %+v", s.Items)
	}
	if err := b.m.Decline(offer.TransferID); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != http.StatusOK {
		t.Errorf("offer answered with HTTP %d", code)
	}
}
