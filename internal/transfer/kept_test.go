package transfer

import (
	"context"
	"fmt"
	"testing"
	"time"

	"chimeralink/internal/protocol"
)

// Texts the user ACCEPTED from an untrusted device are not
// offers "that ended without being accepted" (maxKeptUnaccepted), so they stay in
// the list like any other finished transfer (maxKept).
func TestAcceptedTextsFromUntrustedSenderAreKept(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo") // b does not trust a: every offer prompts
	const n = maxKeptUnaccepted + 5
	var ids []string
	for i := range n {
		id, err := a.m.SendText(b.id.ID, fmt.Sprintf("note %d", i))
		if err != nil {
			t.Fatal(err)
		}
		b.waitState(t, id, StatePending)
		if err := b.m.Accept(id, false); err != nil {
			t.Fatal(err)
		}
		if s := b.waitTerminal(t, id); s.State != StateDone {
			t.Fatalf("text %d: %s %q", i, s.State, s.Reason)
		}
		a.waitTerminal(t, id)
		ids = append(ids, id)
	}
	kept := 0
	for _, s := range b.m.List() {
		if s.Direction == Incoming && s.Kind == protocol.KindText && s.State == StateDone {
			kept++
		}
	}
	missing := []int{}
	for i, id := range ids {
		if _, ok := b.m.Get(id); !ok {
			missing = append(missing, i)
		}
	}
	if kept != n {
		t.Fatalf("the receiver kept %d of %d accepted texts (missing indices %v)", kept, n, missing)
	}
	// The same after a restart.
	waitSaved(t, b, ids[n-1])
	m := NewManager(Options{Identity: b.id, HistoryFile: b.m.opts.HistoryFile})
	defer m.Close()
	for i, id := range ids {
		if s, ok := m.Get(id); !ok || s.State != StateDone || s.Text != fmt.Sprintf("note %d", i) {
			t.Errorf("text %d after a restart: %v %+v", i, ok, s)
		}
	}
}

// A flood of unsolicited offers does not push out a
// text the user accepted from an untrusted device.
func TestFloodKeepsAcceptedText(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo") // b does not trust a
	// The flood is made of prompts that their senders take back; their places would
	// stay taken until they time out (see Manager.abandoned) and turn most of the
	// flood away as busy, so they don't here: this test is about history.
	b.m.holdAbandoned = false
	id, err := a.m.SendText(b.id.ID, "the wifi password is hunter2")
	if err != nil {
		t.Fatal(err)
	}
	b.waitState(t, id, StatePending)
	if err := b.m.Accept(id, false); err != nil {
		t.Fatal(err)
	}
	if s := b.waitTerminal(t, id); s.State != StateDone {
		t.Fatalf("text: %s %q", s.State, s.Reason)
	}
	for range maxKeptUnaccepted + 5 {
		directHangUp(t, b, manyEntries(1))
	}
	if s, ok := b.m.Get(id); !ok || s.Text != "the wifi password is hunter2" {
		t.Fatalf("%d unsolicited offers pushed the accepted text out of the receiver's history (%v %+v)", maxKeptUnaccepted+5, ok, s)
	}
}

// An incoming transfer is "unaccepted" only when it ends declined, cancelled or
// failed straight from the prompt: never when it is done, never once it was accepted.
func TestUnacceptedOnlyStraightFromPending(t *testing.T) {
	pol := &fakePolicy{mode: protocol.ReceiveEveryone, trusted: map[string]bool{}}
	m := NewManager(Options{Policy: pol, DecisionTimeout: time.Hour})
	defer m.Close()
	stranger := protocol.DeviceInfo{ID: fmt.Sprintf("%064x", 7), Name: "Stranger"}
	prompt := func(kind protocol.TransferKind) string {
		t.Helper()
		offer := protocol.Offer{TransferID: protocol.NewID(), Sender: stranger, Kind: kind}
		if kind == protocol.KindText {
			offer.Text = "hello"
		} else {
			offer.Files, offer.TotalSize = []protocol.FileEntry{{Path: "f.txt", Size: 1}}, 1
		}
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go m.HandleOffer(ctx, stranger.ID, "192.0.2.1:1", &offer)
		go revealDirect(m, stranger.ID, offer.TransferID, ctx.Done())
		waitFor(t, 10*time.Second, "prompt", func() bool {
			s, ok := m.Get(offer.TransferID)
			return ok && s.State == StatePending
		})
		return offer.TransferID
	}
	unaccepted := func(id string) bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		x := m.transfers[id]
		if x == nil || !x.state.Terminal() {
			t.Fatalf("%.8s: not finished", id)
		}
		return x.unaccepted
	}
	end := func(id string, st State) {
		t.Helper()
		m.mu.Lock()
		m.transitionLocked(m.transfers[id], st, "test")
		m.mu.Unlock()
		m.afterTerminal()
	}

	text := prompt(protocol.KindText)
	if err := m.Accept(text, false); err != nil {
		t.Fatal(err)
	}
	if unaccepted(text) {
		t.Error("an accepted text (pending → done) counts as unaccepted")
	}
	for _, st := range []State{StateDeclined, StateCancelled, StateFailed} {
		id := prompt(protocol.KindFiles)
		end(id, st)
		if !unaccepted(id) {
			t.Errorf("an offer that went from pending to %s does not count as unaccepted", st)
		}
	}
	files := prompt(protocol.KindFiles)
	if err := m.Accept(files, false); err != nil {
		t.Fatal(err)
	}
	if err := m.Cancel(files); err != nil {
		t.Fatal(err)
	}
	if unaccepted(files) {
		t.Error("an accepted offer cancelled before its upload counts as unaccepted")
	}
}
