package transfer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"chimeralink/internal/peer"
	"chimeralink/internal/protocol"
)

// noEvent fails if n delivered an event with state st for transfer id, once every
// event already queued has been delivered (drainEvents).
func noEvent(t *testing.T, n *node, id string, st State) {
	t.Helper()
	n.drainEvents(t)
	for _, ev := range n.eventsFor(id) {
		if ev.Transfer.State == st {
			t.Errorf("%s: transfer %.8s had a %s event (%q)", n.name, id, st, ev.Transfer.Reason)
		}
	}
}

// waitSaved waits until n's history file lists transfer id (only finished
// transfers are saved, after their last event).
func waitSaved(t *testing.T, n *node, id string) {
	t.Helper()
	waitFor(t, 10*time.Second, n.name+": "+id[:8]+" saved in history", func() bool {
		data, _ := os.ReadFile(n.m.opts.HistoryFile)
		return bytes.Contains(data, []byte(id))
	})
}

// bothDone waits until transfer id is terminal on both nodes and fails unless it is
// done on both.
func bothDone(t *testing.T, what string, from, to *node, id string) {
	t.Helper()
	sa, sb := from.waitTerminal(t, id), to.waitTerminal(t, id)
	if sa.State != StateDone || sb.State != StateDone {
		t.Errorf("%s: sender %s %q / receiver %s %q", what, sa.State, sa.Reason, sb.State, sb.Reason)
	}
}

// ---- zero-byte uploads must not break the keep-alive connection ----

func TestEmptyFolderThenFile(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	empty := filepath.Join(a.root, "New Folder")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	id, err := a.m.SendPaths(b.id.ID, []string{empty})
	if err != nil {
		t.Fatal(err)
	}
	bothDone(t, "empty folder", a, b, id)
	if fi, err := os.Stat(filepath.Join(b.dl, "New Folder")); err != nil || !fi.IsDir() {
		t.Errorf("empty folder not received: %v", err)
	}
	f := writeTestFile(t, filepath.Join(a.root, "photo.jpg"), randBytes(t, 100_000), 0o644, time.Time{})
	for i := range 3 {
		time.Sleep(300 * time.Millisecond)
		id, err := a.m.SendPaths(b.id.ID, []string{f})
		if err != nil {
			t.Fatal(err)
		}
		bothDone(t, fmt.Sprintf("file %d after the empty folder", i+1), a, b, id)
	}
}

func TestZeroByteTransfersBackToBack(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	src := filepath.Join(a.root, "EmptyStuff")
	writeTestFile(t, filepath.Join(src, "e1.txt"), nil, 0o644, time.Time{})
	if err := os.Mkdir(filepath.Join(src, "emptydir"), 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		var id string
		var err error
		if i%2 == 0 {
			id, err = a.m.SendPaths(b.id.ID, []string{src})
		} else {
			id, err = a.m.SendBrowser(b.id.ID, []protocol.FileEntry{{Path: "D", Dir: true}, {Path: "D/z.txt"}})
		}
		if err != nil {
			t.Fatal(err)
		}
		bothDone(t, fmt.Sprintf("zero-byte transfer %d", i+1), a, b, id)
	}
}

func TestEmptyFolderThenPromptedOffer(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	empty := filepath.Join(a.root, "New Folder")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	id, err := a.m.SendPaths(b.id.ID, []string{empty})
	if err != nil {
		t.Fatal(err)
	}
	bothDone(t, "empty folder", a, b, id)

	b.pol.set(func(p *fakePolicy) { p.trusted = map[string]bool{} })
	f := writeTestFile(t, filepath.Join(a.root, "photo.jpg"), []byte("hello"), 0o644, time.Time{})
	id, err = a.m.SendPaths(b.id.ID, []string{f})
	if err != nil {
		t.Fatal(err)
	}
	if s := b.waitState(t, id, StatePending, StateCancelled, StateDeclined, StateFailed); s.State != StatePending {
		t.Fatalf("prompt: %s %q", s.State, s.Reason)
	}
	time.Sleep(200 * time.Millisecond) // the prompt stays up
	if err := b.m.Accept(id, false); err != nil {
		t.Fatalf("accept: %v", err)
	}
	bothDone(t, "prompted offer", a, b, id)
}

// ---- the sender cancels in the middle of an upload ----

func TestSenderCancelMidUpload(t *testing.T) {
	t.Run("shipped", func(t *testing.T) { senderCancelRounds(t, 20, defaultCancelGrace) })
	// The sender tells the receiver before it closes the stream, so the receiver does
	// not even need its grace period.
	t.Run("no receiver grace", func(t *testing.T) { senderCancelRounds(t, 10, 0) })
}

// senderCancelRounds cancels rounds uploads on the sender while the receiver (with
// the given grace) is receiving; every receiver must end "Cancelled by Alpha".
func senderCancelRounds(t *testing.T, rounds int, grace time.Duration) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	b.m.cancelGrace = grace
	big := filepath.Join(a.root, "big.bin")
	out, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	chunk := randBytes(t, 4<<20)
	for range 64 { // 256 MiB: still in flight when the cancel comes
		if _, err := out.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}

	for done, attempts := 0, 0; done < rounds; attempts++ {
		if attempts == rounds+10 {
			t.Fatalf("only %d of %d attempts were cancelled while uploading", done, attempts)
		}
		id, err := a.m.SendPaths(b.id.ID, []string{big})
		if err != nil {
			t.Fatal(err)
		}
		waitFor(t, 20*time.Second, "receiving started", func() bool {
			s, ok := b.m.Get(id)
			return ok && (s.DoneBytes > 0 || s.State.Terminal())
		})
		start := time.Now()
		err = a.m.Cancel(id)
		if d := time.Since(start); d > 1500*time.Millisecond { // it never waits for the network
			t.Errorf("Cancel blocked for %v", d)
		}
		if errors.Is(err, ErrBadState) {
			bothDone(t, "finished before the cancel", a, b, id)
			continue
		} else if err != nil {
			t.Fatal(err)
		}
		done++
		sb := b.waitTerminal(t, id)
		if sb.State != StateCancelled || sb.Reason != "Cancelled by Alpha" {
			t.Errorf("round %d: receiver %s %q, want cancelled \"Cancelled by Alpha\"", done, sb.State, sb.Reason)
		}
		if sa, _ := a.m.Get(id); sa.State != StateCancelled || sa.Reason != "" {
			t.Errorf("round %d: sender %s %q", done, sa.State, sa.Reason)
		}
		b.waitEventState(t, id, StateCancelled)
		noEvent(t, b, id, StateFailed)
		b.noPartialDir(t)
	}
	if names := listDir(t, b.dl); len(names) != 0 {
		t.Errorf("download folder: %q", names)
	}
}

// An older sender closes the stream first and sends DELETE right after: the receiver
// still records the cancellation. Without a DELETE it is a failure.
func TestReceiverWaitsForLateCancel(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	b.m.cancelGrace = 2 * time.Second // the DELETE comes 100 ms late; room for a slow machine
	addr := "127.0.0.1:" + strconv.Itoa(b.port)
	ctx := context.Background()
	for _, withDelete := range []bool{true, false} {
		offer := validOffer(a, []protocol.FileEntry{{Path: "slow.bin", Size: 1 << 20}})
		resp, err := a.client.Offer(ctx, addr, b.id.ID, &offer)
		if err != nil || resp.Status != protocol.StatusAccepted {
			t.Fatalf("offer: %+v, %v", resp, err)
		}
		pr, pw := io.Pipe()
		upCtx, closeStream := context.WithCancel(ctx)
		uploaded := make(chan struct{})
		go func() {
			defer close(uploaded)
			_, _ = a.client.Upload(upCtx, addr, b.id.ID, offer.TransferID, resp.Token, pr, 1<<20)
		}()
		go func() { _, _ = pw.Write(make([]byte, 256<<10)) }()
		id := offer.TransferID
		waitFor(t, 10*time.Second, "receiving started", func() bool {
			s, ok := b.m.Get(id)
			return ok && s.DoneBytes > 0
		})
		closeStream()
		if withDelete {
			time.Sleep(100 * time.Millisecond)
			if err := a.client.Cancel(ctx, addr, b.id.ID, id); err != nil {
				t.Errorf("DELETE: %v", err)
			}
		}
		s := b.waitTerminal(t, id)
		b.waitEventState(t, id, s.State)
		if withDelete {
			if s.State != StateCancelled || s.Reason != "Cancelled by Alpha" {
				t.Errorf("late DELETE: receiver %s %q", s.State, s.Reason)
			}
			noEvent(t, b, id, StateFailed)
		} else if s.State != StateFailed || s.Reason != reasonInterrupted {
			t.Errorf("no DELETE: receiver %s %q", s.State, s.Reason)
		}
		pw.CloseWithError(errors.New("test over"))
		<-uploaded
		b.noPartialDir(t)
	}
}

// Closing the sender mid-upload stops at once: no DELETE handshake (the receiver
// records the broken transfer), nothing left behind.
func TestCloseWhileUploading(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	b.m.recvChunkHook = func() { time.Sleep(2 * time.Millisecond) }
	big := writeTestFile(t, filepath.Join(a.root, "big.bin"), bytes.Repeat([]byte("0123456789abcdef"), 4<<20), 0o644, time.Time{})
	id, err := a.m.SendPaths(b.id.ID, []string{big})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 20*time.Second, "receiving started", func() bool {
		s, ok := b.m.Get(id)
		return ok && s.DoneBytes > 0
	})
	start := time.Now()
	a.m.Close()
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("Close took %v", d)
	}
	if s, _ := a.m.Get(id); s.State != StateCancelled {
		t.Errorf("sender: %s %q", s.State, s.Reason)
	}
	if s := b.waitTerminal(t, id); s.State != StateFailed || s.Reason != reasonInterrupted {
		t.Errorf("receiver: %s %q", s.State, s.Reason)
	}
	b.noPartialDir(t)
}

// ---- a broken offer long-poll ----

// pathProxy forwards TCP connections to target. die simulates a network path that
// silently goes away: the sender's side is reset and nothing new gets through, while
// the target's side stays open (the target does not notice).
type pathProxy struct {
	ln     net.Listener
	target string
	wg     sync.WaitGroup
	mu     sync.Mutex
	front  []net.Conn
	back   []net.Conn
}

func newPathProxy(t *testing.T, target string) *pathProxy {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &pathProxy{ln: ln, target: target}
	p.wg.Add(1)
	go p.serve()
	t.Cleanup(func() {
		p.die()
		p.mu.Lock()
		for _, c := range p.back {
			c.Close()
		}
		p.mu.Unlock()
		p.wg.Wait()
	})
	return p
}

func (p *pathProxy) addr() string { return p.ln.Addr().String() }

func (p *pathProxy) serve() {
	defer p.wg.Done()
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		u, err := net.Dial("tcp4", p.target)
		if err != nil {
			c.Close()
			continue
		}
		p.mu.Lock()
		p.front, p.back = append(p.front, c), append(p.back, u)
		p.mu.Unlock()
		p.wg.Add(2)
		go func() { defer p.wg.Done(); _, _ = io.Copy(u, c) }() // never closes u: the target must not notice
		go func() { defer p.wg.Done(); _, _ = io.Copy(c, u); c.Close() }()
	}
}

func (p *pathProxy) die() {
	p.ln.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.front {
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.SetLinger(0)
		}
		c.Close()
	}
}

// Once a connection is lost after the offer was sent, the offer is not sent to
// another address; the sender fails with a friendly reason and takes the receiver's
// prompt away through the address that still works.
func TestOfferNotResentAfterConnectionLost(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	live := "127.0.0.1:" + strconv.Itoa(b.port)
	px := newPathProxy(t, live)
	b.setAddrs(px.addr(), live)
	var mu sync.Mutex
	offers := map[string]int{}
	a.m.offerFn = func(ctx context.Context, addr, expectedID string, offer *protocol.Offer) (protocol.OfferResponse, error) {
		mu.Lock()
		offers[addr]++
		mu.Unlock()
		resp, err := a.client.Offer(ctx, addr, expectedID, offer)
		if err != nil && addr == px.addr() && errors.Is(err, peer.ErrUnreachable) && ctx.Err() == nil {
			// What peer.Client reports when the connection breaks after the whole
			// request was written; the prompt was already showing, so it was.
			err = fmt.Errorf("%w: %v", peer.ErrConnectionLost, err)
		}
		return resp, err
	}
	f := writeTestFile(t, filepath.Join(a.root, "x.txt"), []byte("x"), 0o644, time.Time{})
	id, err := a.m.SendPaths(b.id.ID, []string{f})
	if err != nil {
		t.Fatal(err)
	}
	b.waitState(t, id, StatePending)
	start := time.Now()
	px.die() // e.g. the Wi-Fi path drops while the prompt is open
	sa := a.waitTerminal(t, id)
	if sa.State != StateFailed || sa.Reason != reasonConnectionLost("Bravo") {
		t.Errorf("sender: %s %q", sa.State, sa.Reason)
	}
	noGoErrors(t, sa.Reason)
	sb := b.waitTerminal(t, id)
	if sb.State != StateCancelled || sb.Reason != "Cancelled by Alpha" {
		t.Errorf("receiver: %s %q", sb.State, sb.Reason)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("the receiver's prompt stayed up for %v", d)
	}
	mu.Lock()
	defer mu.Unlock()
	if offers[live] != 0 || offers[px.addr()] != 1 {
		t.Errorf("offers sent: %v", offers)
	}
}

// An offer that reaches the receiver twice (an earlier attempt got through on a
// connection that was then lost) is answered 409 "duplicate transfer ID": the sender
// shows a neutral reason and takes the first prompt away. (A sender that takes the
// lost long-poll for an unreachable address, as older versions did, retries the offer
// at the next address and gets that 409; one that sees peer.ErrConnectionLost doesn't
// retry it. The outcome is the same.)
func TestDuplicateOfferIsNeutral(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	live := "127.0.0.1:" + strconv.Itoa(b.port)
	px := newPathProxy(t, live)
	b.setAddrs(px.addr(), live)
	id, err := a.m.SendText(b.id.ID, "hello")
	if err != nil {
		t.Fatal(err)
	}
	b.waitState(t, id, StatePending)
	px.die()
	sa := a.waitTerminal(t, id)
	if sa.State != StateFailed || sa.Reason != reasonConnectionLost("Bravo") {
		t.Errorf("sender: %s %q", sa.State, sa.Reason)
	}
	if sb := b.waitTerminal(t, id); sb.State != StateCancelled || sb.Reason != "Cancelled by Alpha" {
		t.Errorf("receiver: %s %q", sb.State, sb.Reason)
	}
}

// Busy answers without a reason, and the other answers to an offer.
func TestOfferAnswers(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	for _, tt := range []struct {
		resp   protocol.OfferResponse
		state  State
		reason string
	}{
		{protocol.OfferResponse{Status: protocol.StatusBusy}, StateDeclined, reasonBusy("Bravo")},
		{protocol.OfferResponse{Status: protocol.StatusDeclined}, StateDeclined, reasonBusy("Bravo")},
		{protocol.OfferResponse{Status: protocol.StatusDeclined, Reason: "Declined by Bravo"}, StateDeclined, "Declined by Bravo"},
		{protocol.OfferResponse{Status: protocol.StatusBusy, Reason: "Bravo is busy\u202e"}, StateDeclined, "Bravo is busy"},
		{protocol.OfferResponse{Status: protocol.StatusError, Reason: duplicateIDReason}, StateFailed, reasonConnectionLost("Bravo")},
		{protocol.OfferResponse{Status: protocol.StatusError, Reason: "invalid offer: no files"}, StateFailed, reasonRejected("Bravo")},
		{protocol.OfferResponse{Status: protocol.StatusTimeout}, StateDeclined, reasonNoResponse("Bravo")},
		{protocol.OfferResponse{Status: protocol.StatusCancelled}, StateCancelled, "Cancelled by Bravo"},
	} {
		a.m.offerFn = func(context.Context, string, string, *protocol.Offer) (protocol.OfferResponse, error) {
			return tt.resp, nil
		}
		id, err := a.m.SendText(b.id.ID, "hi")
		if err != nil {
			t.Fatal(err)
		}
		if s := a.waitTerminal(t, id); s.State != tt.state || s.Reason != tt.reason {
			t.Errorf("answer %+v: %s %q, want %s %q", tt.resp, s.State, s.Reason, tt.state, tt.reason)
		}
	}
}

// ---- an address that answers with another device's key ----

func TestIdentityMismatchTriesNextAddress(t *testing.T) {
	tn := newNet(t)
	a, b, c := tn.add("Alpha"), tn.add("Bravo"), tn.add("Charlie")
	b.trust(a)
	wrong := "127.0.0.1:" + strconv.Itoa(c.port) // answers with Charlie's key
	right := "127.0.0.1:" + strconv.Itoa(b.port)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := ln.Addr().String()
	ln.Close()
	f := writeTestFile(t, filepath.Join(a.root, "doc.txt"), []byte("for Bravo"), 0o644, time.Time{})

	for _, addrs := range [][]string{{wrong, right}, {dead, wrong, right}} {
		b.setAddrs(addrs...)
		id, err := a.m.SendText(b.id.ID, "hi Bravo")
		if err != nil {
			t.Fatal(err)
		}
		bothDone(t, fmt.Sprintf("text via %d addresses", len(addrs)), a, b, id)
		id, err = a.m.SendPaths(b.id.ID, []string{f})
		if err != nil {
			t.Fatal(err)
		}
		bothDone(t, fmt.Sprintf("file via %d addresses", len(addrs)), a, b, id)
	}
	if got, _ := os.ReadFile(filepath.Join(b.dl, "doc.txt")); string(got) != "for Bravo" {
		t.Errorf("received %q", got)
	}
	// No address presents Bravo's key: the security failure is reported.
	for _, addrs := range [][]string{{wrong}, {wrong, dead}, {dead, wrong}} {
		b.setAddrs(addrs...)
		id, err := a.m.SendText(b.id.ID, "hi Bravo")
		if err != nil {
			t.Fatal(err)
		}
		if s := a.waitTerminal(t, id); s.State != StateFailed || s.Reason != reasonSecurity("Bravo") {
			t.Errorf("%d addresses, none Bravo's: %s %q", len(addrs), s.State, s.Reason)
		}
	}
	if n := len(c.m.List()); n != 0 {
		t.Errorf("Charlie received %d offers", n)
	}
}

// ---- trusted senders ----

func TestIsTrustedSender(t *testing.T) {
	pol := &fakePolicy{mode: protocol.ReceiveEveryone, trusted: map[string]bool{"friend": true}}
	m := NewManager(Options{Policy: pol})
	defer m.Close()
	var tc peer.TrustChecker = m
	if !tc.IsTrustedSender("friend") || tc.IsTrustedSender("stranger") {
		t.Error("IsTrustedSender does not follow Policy.IsTrusted")
	}
	pol.set(func(p *fakePolicy) { p.trusted = map[string]bool{} })
	if m.IsTrustedSender("friend") {
		t.Error("trust revoked, still trusted")
	}
	m2 := NewManager(Options{})
	defer m2.Close()
	if m2.IsTrustedSender("friend") {
		t.Error("trusted without a policy")
	}
}

// ---- item summaries ----

func TestItemSummariesAreCapped(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	var paths []string
	for i := range 120 {
		paths = append(paths, writeTestFile(t, filepath.Join(a.root, "many", fmt.Sprintf("f%03d.txt", i)), []byte("x"), 0o644, time.Time{}))
	}
	id, err := a.m.SendPaths(b.id.ID, paths)
	if err != nil {
		t.Fatal(err)
	}
	bothDone(t, "120 files", a, b, id)
	check := func(who string, s Snapshot) {
		t.Helper()
		if len(s.Items) != maxItemSummaries || s.ItemCount != 120 || s.FileCount != 120 {
			t.Errorf("%s: %d items listed, item_count %d, %d files", who, len(s.Items), s.ItemCount, s.FileCount)
			return
		}
		for i, it := range s.Items {
			if it.Name != fmt.Sprintf("f%03d.txt", i) {
				t.Errorf("%s: item %d is %q (not in manifest order)", who, i, it.Name)
				return
			}
		}
	}
	sa, _ := a.m.Get(id)
	sb, _ := b.m.Get(id)
	check("sender", sa)
	check("receiver", sb)
	js, _ := json.Marshal(sb)
	if !bytes.Contains(js, []byte(`"item_count":120`)) {
		t.Errorf("JSON lacks item_count: %.200s", js)
	}
	waitSaved(t, b, id)
	m := NewManager(Options{Identity: b.id, HistoryFile: b.m.opts.HistoryFile})
	defer m.Close()
	s, _ := m.Get(id)
	check("history", s)

	tid, err := a.m.SendText(b.id.ID, "text")
	if err != nil {
		t.Fatal(err)
	}
	if s := b.waitTerminal(t, tid); s.ItemCount != 0 || s.Items == nil || len(s.Items) != 0 {
		t.Errorf("text: %d items listed, item_count %d", len(s.Items), s.ItemCount)
	}
}

// ---- revisions ----

func TestRevisions(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	b.m.recvChunkHook = func() { time.Sleep(20 * time.Millisecond) } // ≥ 600 ms: progress events
	f := writeTestFile(t, filepath.Join(a.root, "r.bin"), randBytes(t, 8<<20), 0o644, time.Time{})
	id, err := a.m.SendPaths(b.id.ID, []string{f})
	if err != nil {
		t.Fatal(err)
	}
	bothDone(t, "transfer", a, b, id)
	var last uint64
	for _, n := range []*node{a, b} {
		n.waitEventState(t, id, StateDone)
		evs := n.eventsFor(id)
		if !slices.ContainsFunc(evs, func(ev Event) bool { return ev.Progress }) {
			t.Errorf("%s: no progress events", n.name)
		}
		prev := uint64(0)
		for i, ev := range evs {
			if ev.Transfer.Rev <= prev {
				t.Errorf("%s: event %d (%s, progress %v) has rev %d after %d", n.name, i, ev.Transfer.State, ev.Progress, ev.Transfer.Rev, prev)
			}
			prev = ev.Transfer.Rev
		}
		s, _ := n.m.Get(id)
		if s.Rev != prev || s.Rev == 0 {
			t.Errorf("%s: Get has rev %d, the last event %d", n.name, s.Rev, prev)
		}
		for _, l := range n.m.List() {
			if l.ID == id && l.Rev != prev {
				t.Errorf("%s: List has rev %d, the last event %d", n.name, l.Rev, prev)
			}
		}
		last = prev
	}

	// History keeps the rev; after a restart new events continue above it.
	waitSaved(t, b, id)
	var mu sync.Mutex
	var evs []Event
	m := NewManager(Options{
		Identity: b.id, HistoryFile: b.m.opts.HistoryFile, Client: b.client,
		Lookup: func(string) (protocol.DeviceInfo, []string, bool) {
			return protocol.DeviceInfo{Name: "Gone"}, []string{"127.0.0.1:1"}, true
		},
		OnEvent: func(ev Event) { mu.Lock(); evs = append(evs, ev); mu.Unlock() },
	})
	defer m.Close()
	if s, _ := m.Get(id); s.Rev != last {
		t.Errorf("reloaded rev %d, want %d", s.Rev, last)
	}
	nid, err := m.SendText(a.id.ID, "later")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "new transfer finished", func() bool {
		s, ok := m.Get(nid)
		return ok && s.State.Terminal()
	})
	m.waitEvents(time.Second)
	mu.Lock()
	defer mu.Unlock()
	if len(evs) == 0 || evs[0].Transfer.Rev <= last {
		t.Errorf("first event after the restart: %+v (stored rev %d)", evs, last)
	}
}

// Entries restored as failed get a newer rev than anything stored.
func TestRevisionsOfRestoredEntries(t *testing.T) {
	done := Snapshot{ID: protocol.NewID(), Direction: Outgoing, Kind: protocol.KindText, State: StateDone, Rev: 5, CreatedAt: time.Now()}
	busy := Snapshot{ID: protocol.NewID(), Direction: Incoming, Kind: protocol.KindFiles, State: StateTransferring, Rev: 9, CreatedAt: time.Now()}
	data, _ := json.Marshal([]Snapshot{done, busy})
	path := filepath.Join(t.TempDir(), "history.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	m := NewManager(Options{HistoryFile: path})
	defer m.Close()
	s1, _ := m.Get(done.ID)
	s2, _ := m.Get(busy.ID)
	if s1.Rev != 5 || s2.State != StateFailed || s2.Rev <= 9 {
		t.Errorf("revs: done %d, restored %s %d", s1.Rev, s2.State, s2.Rev)
	}
	if !slices.ContainsFunc(m.List(), func(s Snapshot) bool { return s.ID == busy.ID && s.Rev == s2.Rev }) {
		t.Error("List and Get disagree")
	}
}

// copyTree (the cross-device fallback of placing) marks every item it creates.
func TestCopyTreeMarks(t *testing.T) {
	src := t.TempDir()
	writeTestFile(t, filepath.Join(src, "A", "x.txt"), []byte("x"), 0o644, time.Time{})
	writeTestFile(t, filepath.Join(src, "A", "sub", "y.txt"), []byte("yy"), 0o755, time.Time{})
	if err := os.Mkdir(filepath.Join(src, "A", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "A")
	var marked []string
	if err := copyTree(filepath.Join(src, "A"), dst, func(p string) {
		if fi, err := os.Stat(p); err != nil || !fi.IsDir() && fi.Size() != 0 {
			t.Errorf("%s marked after its content was written (%v)", p, err)
		}
		rel, _ := filepath.Rel(dst, p)
		marked = append(marked, filepath.ToSlash(rel))
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(marked)
	if want := []string{".", "empty", "sub", "sub/y.txt", "x.txt"}; !slices.Equal(marked, want) {
		t.Errorf("marked %q, want %q", marked, want)
	}
	assertSameTree(t, filepath.Join(src, "A"), dst)
}

// A DELETE can overtake its offer (the offer still waits at the receiver's peer
// server, or travels on a connection that died): the receiver then refuses the offer
// when it arrives instead of accepting a transfer that nobody will send.
func TestCancelBeforeOffer(t *testing.T) {
	tn := newNet(t)
	a, b, c := tn.add("Alpha"), tn.add("Bravo"), tn.add("Charlie")
	b.trust(a)
	b.trust(c)
	addr := "127.0.0.1:" + strconv.Itoa(b.port)
	ctx := context.Background()
	files := []protocol.FileEntry{{Path: "x.txt", Size: 1}}
	early, other := validOffer(a, files), validOffer(c, files)
	for _, id := range []string{early.TransferID, other.TransferID} {
		if err := a.client.Cancel(ctx, addr, b.id.ID, id); err == nil {
			t.Fatal("DELETE of an unknown transfer succeeded")
		}
	}
	resp, err := a.client.Offer(ctx, addr, b.id.ID, &early)
	if err != nil || resp.Status != protocol.StatusCancelled || resp.Token != "" {
		t.Errorf("offer after its DELETE: %+v, %v", resp, err)
	}
	if _, ok := b.m.Get(early.TransferID); ok {
		t.Error("the refused offer was recorded")
	}
	// Only the sender itself can cancel its offers ahead of time.
	resp, err = c.client.Offer(ctx, addr, b.id.ID, &other)
	if err != nil || resp.Status != protocol.StatusAccepted {
		t.Errorf("another device's offer: %+v, %v", resp, err)
	}
	if err := c.client.Cancel(ctx, addr, b.id.ID, other.TransferID); err != nil {
		t.Error(err)
	}
	// Remembered cancellations expire and are bounded.
	late := validOffer(a, files)
	_ = a.client.Cancel(ctx, addr, b.id.ID, late.TransferID)
	b.m.mu.Lock()
	b.m.early[earlyCancel{a.id.ID, late.TransferID}] = time.Now().Add(-2 * earlyCancelTTL)
	b.m.mu.Unlock()
	resp, err = a.client.Offer(ctx, addr, b.id.ID, &late)
	if err != nil || resp.Status != protocol.StatusAccepted {
		t.Errorf("offer long after its DELETE: %+v, %v", resp, err)
	}
	_ = a.client.Cancel(ctx, addr, b.id.ID, late.TransferID)
	for range maxEarlyCancels + 50 {
		b.m.HandleCancel(a.id.ID, protocol.NewID())
	}
	b.m.mu.Lock()
	n := len(b.m.early)
	b.m.mu.Unlock()
	if n > maxEarlyCancels {
		t.Errorf("%d cancellations remembered", n)
	}
}
