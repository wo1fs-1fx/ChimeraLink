package transfer

import (
	"context"
	"errors"
	"fmt"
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

	"chimeralink/internal/peer"
	"chimeralink/internal/protocol"
)

// Tests of the verification code of a transfer (protocol.SASCode): a receiver that
// asks its user about an offer gives the sender its commitment, the sender reveals its
// nonce, the receiver shows the prompt with the code and only then gives its own nonce,
// which the sender checks against the commitment before it shows the same code. Until
// the reveal the offer is unpublished (Manager.verifying).

// addr is the peer API address of n.
func (n *node) addr() string { return "127.0.0.1:" + strconv.Itoa(n.port) }

// rawOffer sends offer from `from` to `to` over TLS with from's peer client, without
// playing the sender's part of the verification; the answer (or a transport error as
// status "transport: …") arrives on the returned channel.
func rawOffer(from, to *node, offer protocol.Offer) <-chan protocol.OfferResponse {
	ch := make(chan protocol.OfferResponse, 1)
	go func() {
		resp, err := from.client.Offer(context.Background(), to.addr(), to.id.ID, &offer)
		if err != nil {
			resp = protocol.OfferResponse{Status: protocol.Status("transport: " + err.Error())}
		}
		ch <- resp
	}()
	return ch
}

// receiverCommitment asks `to` for the status of transfer id as `from` until it carries
// the receiver's verification commitment, and checks that it doesn't carry the
// receiver's nonce yet.
func receiverCommitment(t *testing.T, from, to *node, id string) string {
	t.Helper()
	var st protocol.StatusResponse
	waitFor(t, 10*time.Second, "the receiver's verification commitment", func() bool {
		var err error
		st, err = from.client.Status(context.Background(), to.addr(), to.id.ID, id)
		return err == nil && st.Status == protocol.StatusPending && st.SASCommit != ""
	})
	if st.SASNonce != "" {
		t.Errorf("the status gives the receiver's nonce before the sender revealed its own: %+v", st)
	}
	return st.SASCommit
}

// answer waits for an offer's answer.
func answer(t *testing.T, ch <-chan protocol.OfferResponse) protocol.OfferResponse {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(20 * time.Second):
		t.Fatal("the offer was not answered")
		return protocol.OfferResponse{}
	}
}

// unpublished fails if n published, listed or remembers transfer id in any way. It
// first lets every event already queued reach n (drainEvents), so an event published
// by mistake is seen even when its delivery lags.
func unpublished(t testing.TB, n *node, id string) {
	t.Helper()
	n.drainEvents(t)
	if evs := n.eventsFor(id); len(evs) != 0 {
		t.Errorf("%s published %d events for %.8s (first: %s)", n.name, len(evs), id, evs[0].Transfer.State)
	}
	if _, ok := n.m.Get(id); ok {
		t.Errorf("%s: Get finds %.8s", n.name, id)
	}
	if slices.ContainsFunc(n.m.List(), func(s Snapshot) bool { return s.ID == id }) {
		t.Errorf("%s lists %.8s", n.name, id)
	}
	if data, err := os.ReadFile(n.m.opts.HistoryFile); err == nil && strings.Contains(string(data), id) {
		t.Errorf("%s's history holds %.8s", n.name, id)
	}
}

// failures collects what a check reports instead of failing the test.
type failures struct {
	testing.TB
	errs []string
}

func (f *failures) Helper() {}

func (f *failures) Errorf(format string, args ...any) {
	f.errs = append(f.errs, fmt.Sprintf(format, args...))
}

// TestUnpublishedSeesEventsOnTheirWay: an event that a manager published by mistake is
// caught by unpublished even while its delivery lags behind (a slow event consumer),
// because unpublished drains the dispatcher before it looks.
func TestUnpublishedSeesEventsOnTheirWay(t *testing.T) {
	b := newNet(t).add("linux-laptop")
	b.slowEvents(300 * time.Millisecond)
	id := protocol.NewID()
	b.m.mu.Lock()
	b.m.queueEventLocked(Event{Transfer: Snapshot{ID: id, State: StatePending, Items: []protocol.ItemSummary{}}})
	b.m.mu.Unlock()
	check := &failures{TB: t}
	unpublished(check, b, id)
	if len(check.errs) == 0 {
		t.Fatal("unpublished missed an event that was still being delivered")
	}
	t.Logf("unpublished reported: %q", check.errs)
}

// TestVerificationCodeBothSides: the receiver shows the prompt with the code only after
// the sender revealed its nonce, the code is protocol.SASCode of the sender, the
// receiver and both nonces, the sender shows the same code (an event in state
// waiting), a transfer accepted at once has none, and history keeps none. Events reach
// OnEvent from the manager's dispatcher goroutine, after Get shows the state they
// report, so the checks of the events wait for them; on a loaded host they arrive
// late, which the second run shows on purpose.
func TestVerificationCodeBothSides(t *testing.T) {
	t.Run("events on time", func(t *testing.T) { verificationCodeBothSides(t, 0) })
	t.Run("events delivered late", func(t *testing.T) { verificationCodeBothSides(t, 20*time.Millisecond) })
}

func verificationCodeBothSides(t *testing.T, eventDelay time.Duration) {
	tn := newNet(t)
	a, b := tn.add("Morgan's MacBook Pro"), tn.add("linux-laptop")
	a.slowEvents(eventDelay)
	b.slowEvents(eventDelay)
	p := &sasProxy{Manager: b.m}
	serveProxy(t, b, p)
	for _, kind := range []protocol.TransferKind{protocol.KindText, protocol.KindFiles} {
		var id string
		var err error
		if kind == protocol.KindText {
			id, err = a.m.SendText(b.id.ID, "hello")
		} else {
			id, err = a.m.SendPaths(b.id.ID, []string{writeTestFile(t, filepath.Join(a.root, "notes.txt"), []byte("hi"), 0o644, time.Time{})})
		}
		if err != nil {
			t.Fatal(err)
		}
		sb := b.waitState(t, id, StatePending)
		sa := a.waitCode(t, id)
		if sb.VerifyCode == "" || sa.VerifyCode != sb.VerifyCode || len(sb.VerifyCode) != 7 || sb.VerifyCode[3] != ' ' {
			t.Fatalf("%s: codes %q / %q", kind, sa.VerifyCode, sb.VerifyCode)
		}
		b.m.mu.Lock()
		receiverNonce := b.m.transfers[id].sasNonce
		b.m.mu.Unlock()
		senderNonce := p.revealed(id)
		if want := protocol.SASCode(a.id.ID, b.id.ID, senderNonce, receiverNonce); sb.VerifyCode != want || senderNonce == receiverNonce {
			t.Errorf("%s: code %q, want SASCode of both devices and both nonces %q", kind, sb.VerifyCode, want)
		}
		// The receiver's first event is the prompt, with its code (events arrive in order).
		evs := b.waitEvent(t, id, "at all", func(Event) bool { return true })
		if ev := evs[0]; ev.Transfer.State != StatePending || ev.PrevState != "" || ev.Transfer.VerifyCode != sb.VerifyCode {
			t.Errorf("%s: receiver events %+v", kind, evs)
		}
		// The sender published the code while waiting (an event without a state change).
		a.waitEvent(t, id, "in state waiting with the code "+sb.VerifyCode, func(ev Event) bool {
			return ev.Transfer.State == StateWaiting && ev.PrevState == StateWaiting && ev.Transfer.VerifyCode == sb.VerifyCode
		})
		if err := b.m.Accept(id, false); err != nil {
			t.Fatal(err)
		}
		if s := a.waitTerminal(t, id); s.State != StateDone {
			t.Fatalf("%s: sender %s %q", kind, s.State, s.Reason)
		}
	}
	// Two transfers between the same devices get different codes (almost surely: one
	// in a million), unlike a code of the device pair.
	codes := map[string]bool{}
	for range 3 {
		id, err := a.m.SendText(b.id.ID, "again")
		if err != nil {
			t.Fatal(err)
		}
		b.waitState(t, id, StatePending)
		codes[a.waitCode(t, id).VerifyCode] = true
		if err := b.m.Decline(id); err != nil {
			t.Fatal(err)
		}
		a.waitTerminal(t, id)
	}
	if len(codes) < 2 {
		t.Errorf("three transfers all showed %v", codes)
	}
	// Accepted at once: no code anywhere.
	b.trust(a)
	id, err := a.m.SendText(b.id.ID, "trusted")
	if err != nil {
		t.Fatal(err)
	}
	if sa, sb := a.waitTerminal(t, id), b.waitTerminal(t, id); sa.VerifyCode != "" || sb.VerifyCode != "" || sb.State != StateDone {
		t.Errorf("accepted at once: codes %q / %q, %s", sa.VerifyCode, sb.VerifyCode, sb.State)
	}
	// History has no codes.
	waitSaved(t, b, id)
	if data, err := os.ReadFile(b.m.opts.HistoryFile); err != nil || strings.Contains(string(data), "verify_code") {
		t.Errorf("history: %v %s", err, data)
	}
}

// TestMalformedRevealEndsTheOffer: a malformed nonce (or a body that isn't a JSON
// object) is answered 400 and ends the offer declined ("The verification failed."),
// unpublished; the long-poll answers declined with that reason, and there is no second
// chance.
func TestMalformedRevealEndsTheOffer(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Morgan's MacBook Pro"), tn.add("linux-laptop")
	for _, reveal := range []func(id string) (int, error){
		func(id string) (int, error) { // malformed
			_, err := a.client.RevealSAS(context.Background(), b.addr(), b.id.ID, id, "1234")
			return http.StatusBadRequest, err
		},
		func(id string) (int, error) { // uppercase
			_, err := a.client.RevealSAS(context.Background(), b.addr(), b.id.ID, id, strings.ToUpper(protocol.NewSASNonce()))
			return http.StatusBadRequest, err
		},
		func(id string) (int, error) { // not a JSON object
			code, _ := rawPost(t, a, b, protocol.TransferSASPath(id), []string{"x"})
			return code, nil
		},
	} {
		offer := validOffer(a, []protocol.FileEntry{{Path: "notes.txt", Size: 2}})
		ch := rawOffer(a, b, offer)
		receiverCommitment(t, a, b, offer.TransferID)
		code, err := reveal(offer.TransferID)
		if code != http.StatusBadRequest || err != nil && !strings.Contains(err.Error(), "HTTP 400") {
			t.Errorf("malformed reveal: %d %v", code, err)
		}
		if r := answer(t, ch); r.Status != protocol.StatusDeclined || r.Reason != reasonVerifyFailed || r.Token != "" {
			t.Errorf("offer answered %+v", r)
		}
		unpublished(t, b, offer.TransferID)
		// The offer is gone: no status, no second chance.
		if _, err := a.client.Status(context.Background(), b.addr(), b.id.ID, offer.TransferID); err == nil {
			t.Error("the declined offer still has a status")
		}
		if _, err := a.client.RevealSAS(context.Background(), b.addr(), b.id.ID, offer.TransferID, protocol.NewSASNonce()); err == nil {
			t.Error("a well-formed nonce was taken after a malformed one")
		}
	}
	if n := b.logCount("verification nonce is malformed"); n != 3 {
		t.Errorf("%d log lines about malformed nonces, want 3", n)
	}
	if n := b.m.PendingCount(); n != 0 {
		t.Errorf("%d prompts", n)
	}
}

// TestVerificationTimeout: an offer whose sender reveals no nonce within the
// verification timeout ends declined ("The other device didn't finish the
// verification."), unpublished and logged once; its pending slot is free again.
func TestVerificationTimeout(t *testing.T) {
	if defaultVerifyTimeout != 15*time.Second {
		t.Errorf("verification timeout %v, want 15s", defaultVerifyTimeout)
	}
	tn := newNet(t)
	a, b := tn.add("Morgan's MacBook Pro"), tn.add("linux-laptop")
	b.m.verifyTimeout = 400 * time.Millisecond
	var ids []string
	var chs []<-chan protocol.OfferResponse
	for range maxPendingPerSender {
		offer := validOffer(a, []protocol.FileEntry{{Path: "notes.txt", Size: 2}})
		ids = append(ids, offer.TransferID)
		chs = append(chs, rawOffer(a, b, offer))
		receiverCommitment(t, a, b, offer.TransferID)
	}
	// Meanwhile they hold the sender's pending slots: a third offer is busy.
	third := validOffer(a, []protocol.FileEntry{{Path: "third.txt", Size: 2}})
	if r := answer(t, rawOffer(a, b, third)); r.Status != protocol.StatusBusy {
		t.Errorf("a third offer while two wait for their nonces: %+v", r)
	}
	start := time.Now()
	for i, ch := range chs {
		if r := answer(t, ch); r.Status != protocol.StatusDeclined || r.Reason != reasonVerifyTimeout {
			t.Errorf("offer %d answered %+v", i, r)
		}
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("answered after %v", d)
	}
	for _, id := range ids {
		unpublished(t, b, id)
	}
	if n := b.logCount("didn't finish the verification"); n != len(ids) {
		t.Errorf("%d log lines for %d expired offers", n, len(ids))
	}
	// The slots are free again: a sender that reveals in time gets its prompt.
	id, err := a.m.SendText(b.id.ID, "in time")
	if err != nil {
		t.Fatal(err)
	}
	b.waitState(t, id, StatePending)
}

// TestSecondRevealConflicts: the answer to the reveal carries the receiver's nonce,
// which matches the commitment; the transfer is a prompt by then and a second reveal is
// answered 409, like a reveal for a transfer that doesn't wait for one; the status
// carries the commitment, and the nonce once the prompt shows, only while the transfer
// is pending.
func TestSecondRevealConflicts(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Morgan's MacBook Pro"), tn.add("linux-laptop")
	offer := validOffer(a, []protocol.FileEntry{{Path: "notes.txt", Size: 2}})
	ch := rawOffer(a, b, offer)
	commit := receiverCommitment(t, a, b, offer.TransferID)
	ctx := context.Background()
	ours := protocol.NewSASNonce()
	theirs, err := a.client.RevealSAS(ctx, b.addr(), b.id.ID, offer.TransferID, ours)
	if err != nil || protocol.SASCommitment(theirs) != commit {
		t.Fatalf("reveal: %q %v; the receiver's nonce must match its commitment", theirs, err)
	}
	s, _ := b.m.Get(offer.TransferID) // published before the answer
	if want := protocol.SASCode(a.id.ID, b.id.ID, ours, theirs); s.State != StatePending || s.VerifyCode != want {
		t.Errorf("when the answer arrived: %s code %q, want a prompt with %q", s.State, s.VerifyCode, want)
	}
	for _, nonce := range []string{ours, protocol.NewSASNonce(), "bad"} {
		if code, _ := rawPost(t, a, b, protocol.TransferSASPath(offer.TransferID), protocol.SASReveal{Nonce: nonce}); code != http.StatusConflict {
			t.Errorf("second reveal: HTTP %d, want 409", code)
		}
	}
	if st, err := a.client.Status(ctx, b.addr(), b.id.ID, offer.TransferID); err != nil || st.Status != protocol.StatusPending ||
		st.SASCommit != commit || st.SASNonce != theirs {
		t.Errorf("status of the prompt: %+v %v", st, err)
	}
	if s, _ := b.m.Get(offer.TransferID); s.State != StatePending || s.VerifyCode == "" {
		t.Errorf("after the second reveals: %s %q", s.State, s.VerifyCode)
	}
	if err := b.m.Decline(offer.TransferID); err != nil {
		t.Fatal(err)
	}
	if r := answer(t, ch); r.Status != protocol.StatusDeclined {
		t.Errorf("answer %+v", r)
	}
	if st, err := a.client.Status(ctx, b.addr(), b.id.ID, offer.TransferID); err != nil || st.Status != protocol.StatusDeclined ||
		st.SASNonce != "" || st.SASCommit != "" {
		t.Errorf("status after the decision: %+v %v", st, err)
	}
	if code, _ := rawPost(t, a, b, protocol.TransferSASPath(offer.TransferID), protocol.SASReveal{Nonce: ours}); code != http.StatusConflict {
		t.Errorf("reveal after the decision: HTTP %d, want 409", code)
	}
	// A transfer accepted at once never waited for a nonce either.
	b.trust(a)
	quick := validOffer(a, []protocol.FileEntry{{Path: "quick.txt", Size: 2}})
	if r := answer(t, rawOffer(a, b, quick)); r.Status != protocol.StatusAccepted {
		t.Fatalf("trusted offer: %+v", r)
	}
	if st, err := a.client.Status(ctx, b.addr(), b.id.ID, quick.TransferID); err != nil || st.SASNonce != "" || st.SASCommit != "" {
		t.Errorf("status of a transfer accepted at once: %+v %v", st, err)
	}
	if code, _ := rawPost(t, a, b, protocol.TransferSASPath(quick.TransferID), protocol.SASReveal{Nonce: ours}); code != http.StatusConflict {
		t.Errorf("reveal for a transfer accepted at once: HTTP %d, want 409", code)
	}
}

// TestVerificationOnlyForTheSender: another device gets 404 for the status (no
// commitment, no nonce) and for a reveal of someone else's transfer, which goes on
// unharmed; an unknown transfer is 404 too.
func TestVerificationOnlyForTheSender(t *testing.T) {
	tn := newNet(t)
	a, b, c := tn.add("Morgan's MacBook Pro"), tn.add("linux-laptop"), tn.add("Gaming PC")
	b.trust(c) // even a trusted device
	offer := validOffer(a, []protocol.FileEntry{{Path: "notes.txt", Size: 2}})
	ch := rawOffer(a, b, offer)
	commit := receiverCommitment(t, a, b, offer.TransferID)
	ctx := context.Background()
	ours := protocol.NewSASNonce()
	if st, err := c.client.Status(ctx, b.addr(), b.id.ID, offer.TransferID); err == nil || st.SASNonce != "" || st.SASCommit != "" {
		t.Errorf("another device's status request: %+v %v", st, err)
	}
	if code, body := rawPost(t, c, b, protocol.TransferSASPath(offer.TransferID), protocol.SASReveal{Nonce: ours}); code != http.StatusNotFound {
		t.Errorf("another device's reveal: HTTP %d %s", code, body)
	}
	if code, _ := rawPost(t, c, b, protocol.TransferSASPath(offer.TransferID), protocol.SASReveal{Nonce: "bad"}); code != http.StatusNotFound {
		t.Errorf("another device's bad reveal: HTTP %d", code)
	}
	if code, _ := rawPost(t, a, b, protocol.TransferSASPath(protocol.NewID()), protocol.SASReveal{Nonce: ours}); code != http.StatusNotFound {
		t.Errorf("reveal for an unknown transfer: HTTP %d", code)
	}
	if code, _ := rawPost(t, a, b, protocol.TransferSASPath("nope"), protocol.SASReveal{Nonce: ours}); code != http.StatusNotFound {
		t.Errorf("reveal for a malformed ID: HTTP %d", code)
	}
	unpublished(t, b, offer.TransferID)
	// The sender still verifies its transfer.
	theirs, err := a.client.RevealSAS(ctx, b.addr(), b.id.ID, offer.TransferID, ours)
	if err != nil || protocol.SASCommitment(theirs) != commit {
		t.Fatalf("the sender's reveal: %q %v", theirs, err)
	}
	s := b.waitState(t, offer.TransferID, StatePending)
	if want := protocol.SASCode(a.id.ID, b.id.ID, ours, theirs); s.VerifyCode != want {
		t.Errorf("code %q, want %q", s.VerifyCode, want)
	}
	// Once the prompt shows, still nobody else gets its status.
	if st, err := c.client.Status(ctx, b.addr(), b.id.ID, offer.TransferID); err == nil || st.SASNonce != "" {
		t.Errorf("another device's status request of the prompt: %+v %v", st, err)
	}
	if err := b.m.Decline(offer.TransferID); err != nil {
		t.Fatal(err)
	}
	answer(t, ch)
}

// TestVerifyingOfferIsUnpublished: while an offer waits for its sender's nonce nothing
// shows it (no event, not listed, no prompt count) and it can't be accepted, declined or
// cancelled here; it counts against the pending limits and budgets like a prompt; the
// sender can cancel it (DELETE), and Close ends it, both unpublished.
func TestVerifyingOfferIsUnpublished(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Morgan's MacBook Pro"), tn.add("linux-laptop")
	files := manyEntries(100)
	b.m.mu.Lock()
	b.m.pendingByteBudget = manifestCost(files) + 10
	b.m.mu.Unlock()
	offer := validOffer(a, files)
	ch := rawOffer(a, b, offer)
	receiverCommitment(t, a, b, offer.TransferID)
	unpublished(t, b, offer.TransferID)
	if n := b.m.PendingCount(); n != 0 {
		t.Errorf("PendingCount %d", n)
	}
	for name, fn := range map[string]func(string) error{
		"Accept": func(id string) error { return b.m.Accept(id, true) }, "Decline": b.m.Decline, "Cancel": b.m.Cancel,
	} {
		if err := fn(offer.TransferID); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v, want ErrNotFound", name, err)
		}
	}
	// The untrusted manifest budget is taken.
	if resp, ok := precheck(b, tn.add("Gaming PC").id.ID, 100); ok || resp.Status != protocol.StatusBusy {
		t.Errorf("precheck with the budget taken by a verifying offer: %v %+v", ok, resp)
	}
	// The sender takes it back: nothing was shown, so its place is free at once.
	if err := a.client.Cancel(context.Background(), b.addr(), b.id.ID, offer.TransferID); err != nil {
		t.Fatal(err)
	}
	if r := answer(t, ch); r.Status != protocol.StatusCancelled {
		t.Errorf("answer after DELETE: %+v", r)
	}
	unpublished(t, b, offer.TransferID)
	if _, ok := precheck(b, a.id.ID, 100); !ok {
		t.Error("the budget is still taken")
	}

	// Close ends a verifying offer: answered cancelled by the receiver, unpublished.
	late := validOffer(a, manyEntries(1))
	ch = rawOffer(a, b, late)
	receiverCommitment(t, a, b, late.TransferID)
	start := time.Now()
	b.m.Close()
	if d := time.Since(start); d > 3500*time.Millisecond {
		t.Errorf("Close took %v", d)
	}
	if r := answer(t, ch); r.Status != protocol.StatusCancelled || r.Reason != "Cancelled by linux-laptop" {
		t.Errorf("answer after Close: %+v", r)
	}
	unpublished(t, b, late.TransferID)
}

// sasProxy serves the peer API of a node's manager with some verification answers
// replaced, as a broken or hostile receiver would give them, and records the nonces
// that senders reveal.
type sasProxy struct {
	*Manager
	status func(protocol.StatusResponse) protocol.StatusResponse // nil: unchanged
	// reveal, if set, answers reveals instead of the manager's HandleSAS (which it may
	// call itself).
	reveal func(senderID, id, nonce string) (string, int, string)

	mu    sync.Mutex
	nonce map[string]string // by transfer ID
}

func (p *sasProxy) HandleStatus(senderID, id string) (protocol.StatusResponse, bool) {
	st, ok := p.Manager.HandleStatus(senderID, id)
	if ok && p.status != nil {
		st = p.status(st)
	}
	return st, ok
}

func (p *sasProxy) HandleSAS(senderID, id, nonce string) (string, int, string) {
	p.mu.Lock()
	if p.nonce == nil {
		p.nonce = map[string]string{}
	}
	p.nonce[id] = nonce
	p.mu.Unlock()
	if p.reveal != nil {
		return p.reveal(senderID, id, nonce)
	}
	return p.Manager.HandleSAS(senderID, id, nonce)
}

// revealed returns the nonce that the sender of transfer id revealed.
func (p *sasProxy) revealed(id string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.nonce[id]
}

// serveProxy starts a peer server for p with n's identity and makes it n's only address.
func serveProxy(t *testing.T, n *node, p *sasProxy) {
	t.Helper()
	srv := peer.NewServer(n.id, p, nil)
	port, err := srv.Start(0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	n.setAddrs("127.0.0.1:" + strconv.Itoa(port))
}

// TestSenderCantSetUpCode: when the receiver gives a malformed commitment, refuses the
// reveal or answers it with a nonce that doesn't match its commitment, the sender fails
// with "Couldn't set up the verification code with NAME.", shows no code and takes the
// offer back (DELETE) at once; when the receiver declines an offer as unverified, the
// sender shows the same reason.
func TestSenderCantSetUpCode(t *testing.T) {
	for _, tc := range []struct {
		name  string
		proxy func(p *sasProxy)
		shown bool // the receiver showed the prompt before the sender gave up
	}{
		{"malformed commitment", func(p *sasProxy) {
			p.status = func(st protocol.StatusResponse) protocol.StatusResponse {
				if st.SASCommit != "" {
					st.SASCommit = "XYZ"
				}
				return st
			}
		}, false},
		{"reveal refused", func(p *sasProxy) {
			p.reveal = func(string, string, string) (string, int, string) { return "", http.StatusBadRequest, "no" }
		}, false},
		{"reveal never arrives", func(p *sasProxy) {
			p.reveal = func(string, string, string) (string, int, string) { return "", http.StatusNotFound, "unknown transfer" }
		}, false},
		{"nonce doesn't match the commitment", func(p *sasProxy) {
			p.reveal = func(senderID, id, nonce string) (string, int, string) {
				if _, code, reason := p.Manager.HandleSAS(senderID, id, nonce); code != http.StatusOK {
					return "", code, reason
				}
				return protocol.NewSASNonce(), http.StatusOK, "" // another nonce than the committed one
			}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tn := newNet(t)
			a, b := tn.add("Morgan's MacBook Pro"), tn.add("linux-laptop")
			p := &sasProxy{Manager: b.m}
			tc.proxy(p)
			serveProxy(t, b, p)
			id, err := a.m.SendText(b.id.ID, "hello")
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			if s := a.waitTerminal(t, id); s.State != StateFailed || s.Reason != "Couldn't set up the verification code with linux-laptop." || s.VerifyCode != "" {
				t.Errorf("sender: %s %q code %q", s.State, s.Reason, s.VerifyCode)
			}
			// The DELETE ended the offer long before its verification (or decision) timeout.
			if tc.shown {
				if s := b.waitTerminal(t, id); s.State != StateCancelled {
					t.Errorf("receiver: %s %q", s.State, s.Reason)
				}
			} else {
				waitFor(t, 5*time.Second, "the offer taken back", func() bool {
					b.m.mu.Lock()
					defer b.m.mu.Unlock()
					return len(b.m.verifying) == 0
				})
				unpublished(t, b, id)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("took %v", d)
			}
		})
	}
	t.Run("declined as unverified", func(t *testing.T) {
		tn := newNet(t)
		a, b := tn.add("Morgan's MacBook Pro"), tn.add("linux-laptop")
		b.m.verifyTimeout = 300 * time.Millisecond
		p := &sasProxy{Manager: b.m, status: func(st protocol.StatusResponse) protocol.StatusResponse {
			st.SASCommit = "" // the sender never learns the receiver's commitment
			return st
		}}
		serveProxy(t, b, p)
		id, err := a.m.SendText(b.id.ID, "hello")
		if err != nil {
			t.Fatal(err)
		}
		if s := a.waitTerminal(t, id); s.State != StateFailed || s.Reason != "Couldn't set up the verification code with linux-laptop." {
			t.Errorf("sender: %s %q", s.State, s.Reason)
		}
		if p.revealed(id) != "" {
			t.Error("the sender revealed its nonce without a commitment")
		}
		unpublished(t, b, id)
	})
}

// TestSenderRecoversLostRevealAnswer: when the receiver took the nonce but its answer
// doesn't say so (here: 409, as for a second reveal), the sender finds the receiver's
// nonce in the transfer's status, checks it against the commitment and shows the code.
func TestSenderRecoversLostRevealAnswer(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Morgan's MacBook Pro"), tn.add("linux-laptop")
	p := &sasProxy{Manager: b.m}
	p.reveal = func(senderID, id, nonce string) (string, int, string) {
		if _, code, reason := p.Manager.HandleSAS(senderID, id, nonce); code != http.StatusOK {
			return "", code, reason
		}
		return "", http.StatusConflict, "the transfer is not waiting for a verification nonce"
	}
	serveProxy(t, b, p)
	id, err := a.m.SendText(b.id.ID, "hello")
	if err != nil {
		t.Fatal(err)
	}
	sb := b.waitState(t, id, StatePending)
	if sa := a.waitCode(t, id); sa.VerifyCode != sb.VerifyCode || sa.State != StateWaiting {
		t.Errorf("codes %q / %q (sender %s)", sa.VerifyCode, sb.VerifyCode, sa.State)
	}
	if err := b.m.Accept(id, false); err != nil {
		t.Fatal(err)
	}
	if s := a.waitTerminal(t, id); s.State != StateDone {
		t.Errorf("sender: %s %q", s.State, s.Reason)
	}
}

// TestExecBitsOnlyFromTrustedSenders: received files keep their executable bit only
// when the sender is trusted when the transfer is accepted: auto-accepted, accepted
// with "Always accept", or already trusted. Otherwise they arrive 0644.
func TestExecBitsOnlyFromTrustedSenders(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no executable bits on Windows")
	}
	tn := newNet(t)
	a, b := tn.add("Morgan's MacBook Pro"), tn.add("linux-laptop")
	src := filepath.Join(a.root, "src")
	script := writeTestFile(t, filepath.Join(src, "run.command"), []byte("#!/bin/sh\necho hi\n"), 0o755, time.Time{})
	plain := writeTestFile(t, filepath.Join(src, "notes.txt"), []byte("hi"), 0o644, time.Time{})
	send := func(setup func(), decide func(id string)) (scriptMode, plainMode os.FileMode) {
		t.Helper()
		for _, f := range listDir(t, b.dl) {
			if err := os.RemoveAll(filepath.Join(b.dl, f)); err != nil {
				t.Fatal(err)
			}
		}
		setup()
		id, err := a.m.SendPaths(b.id.ID, []string{script, plain})
		if err != nil {
			t.Fatal(err)
		}
		decide(id)
		if s := b.waitTerminal(t, id); s.State != StateDone {
			t.Fatalf("receiver: %s %q", s.State, s.Reason)
		}
		for i, name := range []string{"run.command", "notes.txt"} {
			fi, err := os.Stat(filepath.Join(b.dl, name))
			if err != nil {
				t.Fatal(err)
			}
			if i == 0 {
				scriptMode = fi.Mode().Perm()
			} else {
				plainMode = fi.Mode().Perm()
			}
		}
		return scriptMode, plainMode
	}
	prompt := func(trust bool) func(id string) {
		return func(id string) {
			b.waitState(t, id, StatePending)
			if err := b.m.Accept(id, trust); err != nil {
				t.Fatal(err)
			}
		}
	}
	untrust := func() { b.pol.set(func(p *fakePolicy) { p.trusted = map[string]bool{}; p.auto = true }) }
	for _, tc := range []struct {
		name   string
		setup  func()
		decide func(id string)
		want   os.FileMode
	}{
		{"untrusted, accepted", untrust, prompt(false), 0o644},
		{"untrusted, accepted with Always accept", untrust, prompt(true), 0o755},
		{"trusted, auto-accepted", func() { b.trust(a) }, func(string) {}, 0o755},
		{"trusted, auto-accept off", func() { b.trust(a); b.pol.set(func(p *fakePolicy) { p.auto = false }) }, prompt(false), 0o755},
		{"untrusted before it was accepted", func() { b.trust(a); b.pol.set(func(p *fakePolicy) { p.auto = false }) }, func(id string) {
			b.waitState(t, id, StatePending)
			b.pol.set(func(p *fakePolicy) { p.trusted = map[string]bool{} })
			if err := b.m.Accept(id, false); err != nil {
				t.Fatal(err)
			}
		}, 0o644},
	} {
		scriptMode, plainMode := send(tc.setup, tc.decide)
		if scriptMode != tc.want || plainMode != 0o644 {
			t.Errorf("%s: run.command %v, notes.txt %v; want %v and -rw-r--r--", tc.name, scriptMode, plainMode, tc.want)
		}
	}
}
