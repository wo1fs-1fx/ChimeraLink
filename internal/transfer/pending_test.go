package transfer

import (
	"context"
	"encoding/hex"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"chimeralink/internal/peer"
	"chimeralink/internal/protocol"
)

// madeUpSender returns a new random device ID; trusted ones are added to n's policy.
func madeUpSender(t *testing.T, n *node, trusted bool) string {
	t.Helper()
	id := hex.EncodeToString(randBytes(t, 32))
	if trusted {
		n.pol.set(func(p *fakePolicy) { p.trusted[id] = true })
	}
	return id
}

// offerDirect hands an offer from senderID straight to n's manager (no TLS): a text
// offer when files is nil. It returns once the offer was answered or shows as a
// prompt (pending true; the sender's part of the verification is played as the sender
// would); a prompt waits until n decides or the test ends.
func offerDirect(t *testing.T, n *node, senderID string, files []protocol.FileEntry) (id string, resp protocol.OfferResponse, pending bool) {
	t.Helper()
	offer := protocol.Offer{TransferID: protocol.NewID(), Sender: protocol.DeviceInfo{ID: senderID, Name: "Direct"},
		Kind: protocol.KindText, Text: "hello"}
	if files != nil {
		offer.Kind, offer.Text, offer.Files = protocol.KindFiles, "", files
		for _, f := range files {
			offer.TotalSize += f.Size
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	answered := make(chan protocol.OfferResponse, 1)
	go func() {
		_, r := n.m.HandleOffer(ctx, senderID, "192.0.2.9:40000", &offer)
		answered <- r
	}()
	go revealDirect(n.m, senderID, offer.TransferID, ctx.Done())
	deadline := time.Now().Add(20 * time.Second)
	for {
		select {
		case r := <-answered:
			return offer.TransferID, r, false
		default:
		}
		if s, ok := n.m.Get(offer.TransferID); ok && s.State == StatePending {
			return offer.TransferID, protocol.OfferResponse{}, true
		}
		if time.Now().After(deadline) {
			t.Fatalf("offer %.8s neither answered nor pending", offer.TransferID)
		}
		time.Sleep(time.Millisecond)
	}
}

// mustPrompt offers directly and fails unless the offer shows as a prompt.
func mustPrompt(t *testing.T, n *node, senderID string, files []protocol.FileEntry) string {
	t.Helper()
	id, resp, pending := offerDirect(t, n, senderID, files)
	if !pending {
		t.Fatalf("offer from %.8s answered %+v, want a prompt", senderID, resp)
	}
	return id
}

// mustBeBusy offers directly and fails unless the offer is answered busy.
func mustBeBusy(t *testing.T, n *node, senderID string, files []protocol.FileEntry) {
	t.Helper()
	id, resp, pending := offerDirect(t, n, senderID, files)
	if pending || resp.Status != protocol.StatusBusy || resp.Reason != reasonBusy(n.name) {
		t.Fatalf("offer from %.8s: pending %v, answer %+v; want busy", senderID, pending, resp)
	}
	if _, ok := n.m.Get(id); ok {
		t.Fatal("an offer answered busy was recorded")
	}
}

// precheck calls PrecheckOffer as the peer server does before reading an offer.
func precheck(n *node, senderID string, size int64) (protocol.OfferResponse, bool) {
	var pc peer.OfferPrechecker = n.m
	return pc.PrecheckOffer(senderID, "192.0.2.9:40000", size)
}

// Untrusted devices that fill their pending prompts (throwaway identities,
// two prompts each) never make a trusted device's offer busy when trusted offers
// need a prompt too (auto-accept off).
func TestTrustedNotBlockedByUntrustedPrompts(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	b.pol.set(func(p *fakePolicy) { p.auto = false })
	for i := range maxPending / maxPendingPerSender {
		e := tn.add("Evil" + strconv.Itoa(i))
		for range maxPendingPerSender {
			id, err := e.m.SendText(b.id.ID, "spam")
			if err != nil {
				t.Fatal(err)
			}
			b.waitState(t, id, StatePending)
		}
	}
	// The untrusted prompts are full…
	extra := tn.add("Evil")
	id, err := extra.m.SendText(b.id.ID, "more spam")
	if err != nil {
		t.Fatal(err)
	}
	if s := extra.waitTerminal(t, id); s.State != StateDeclined || s.Reason != reasonBusy("Bravo") {
		t.Errorf("one more untrusted offer: %s %q, want busy", s.State, s.Reason)
	}
	if resp, ok := precheck(b, extra.id.ID, 100); ok || resp.Status != protocol.StatusBusy {
		t.Errorf("precheck of one more untrusted offer: %v %+v", ok, resp)
	}
	// …but the trusted device's offer is shown.
	if resp, ok := precheck(b, a.id.ID, 100); !ok {
		t.Errorf("precheck of the trusted device's offer: %+v", resp)
	}
	id, err = a.m.SendText(b.id.ID, "from my trusted Mac")
	if err != nil {
		t.Fatal(err)
	}
	b.waitState(t, id, StatePending)
	if n := b.m.PendingCount(); n != maxPending+1 {
		t.Errorf("%d prompts, want %d", n, maxPending+1)
	}
	if err := b.m.Accept(id, false); err != nil {
		t.Fatal(err)
	}
	if s := a.waitTerminal(t, id); s.State != StateDone {
		t.Errorf("trusted sender: %s %q", s.State, s.Reason)
	}
}

// Trusted and untrusted prompts have separate caps, maxPending overall and
// maxPendingPerSender per sender each; PrecheckOffer agrees with HandleOffer.
func TestPendingCapsPerClass(t *testing.T) {
	tn := newNet(t)
	b := tn.add("Bravo")
	b.pol.set(func(p *fakePolicy) { p.auto = false })
	type class struct {
		name    string
		trusted bool
	}
	for _, c := range []class{{"untrusted", false}, {"trusted", true}} {
		var senders []string
		for range maxPending / maxPendingPerSender {
			s := madeUpSender(t, b, c.trusted)
			for range maxPendingPerSender {
				mustPrompt(t, b, s, nil)
			}
			senders = append(senders, s)
		}
		// A third prompt from one sender and a first one from a new sender are busy.
		newcomer := madeUpSender(t, b, c.trusted)
		for _, s := range []string{senders[0], newcomer} {
			if resp, ok := precheck(b, s, 10); ok || resp.Status != protocol.StatusBusy || resp.Reason != reasonBusy("Bravo") {
				t.Errorf("%s: precheck with %d prompts: %v %+v", c.name, maxPending, ok, resp)
			}
			mustBeBusy(t, b, s, nil)
		}
	}
	if n := b.m.PendingCount(); n != 2*maxPending {
		t.Errorf("%d prompts, want %d", n, 2*maxPending)
	}
	// Declining a trusted prompt makes room for trusted senders only.
	var trustedPrompt string
	for _, s := range b.m.List() {
		if s.State == StatePending && s.Trusted {
			trustedPrompt = s.ID
			break
		}
	}
	if err := b.m.Decline(trustedPrompt); err != nil {
		t.Fatal(err)
	}
	if _, ok := precheck(b, madeUpSender(t, b, false), 10); ok {
		t.Error("an untrusted offer fits after a trusted prompt was declined")
	}
	trusted := madeUpSender(t, b, true)
	if resp, ok := precheck(b, trusted, 10); !ok {
		t.Errorf("precheck of a trusted offer after a decline: %+v", resp)
	}
	mustPrompt(t, b, trusted, nil)
}

// Undecided offers from untrusted devices may hold at most
// pendingByteBudget of manifest, measured as Σ(len(path) + 48) per entry; the
// precheck measures the offer it checks by its declared size. Text offers have no
// manifest, and trusted devices are not affected.
func TestUntrustedManifestByteBudget(t *testing.T) {
	tn := newNet(t)
	b := tn.add("Bravo")
	b.pol.set(func(p *fakePolicy) { p.auto = false })
	files := manyEntries(100) // 8-byte paths
	cost := manifestCost(files)
	if cost != 100*(8+48) {
		t.Fatalf("manifestCost = %d", cost)
	}
	b.m.mu.Lock()
	b.m.pendingByteBudget = 3 * cost
	b.m.mu.Unlock()

	s1, s2, s3, s4 := madeUpSender(t, b, false), madeUpSender(t, b, false), madeUpSender(t, b, false), madeUpSender(t, b, false)
	first := mustPrompt(t, b, s1, files)
	mustPrompt(t, b, s1, files)
	if resp, ok := precheck(b, s2, cost); !ok {
		t.Errorf("precheck of an offer that just fits: %+v", resp)
	}
	if resp, ok := precheck(b, s2, cost+1); ok || resp.Status != protocol.StatusBusy || resp.Reason != reasonBusy("Bravo") {
		t.Errorf("precheck of an offer one byte too big: %v %+v", ok, resp)
	}
	mustPrompt(t, b, s2, files)
	// The budget is used up: one more entry is busy, a text offer still shows.
	if _, ok := precheck(b, s3, 1); ok {
		t.Error("precheck with the budget used up")
	}
	mustBeBusy(t, b, s3, manyEntries(1))
	mustPrompt(t, b, s3, nil)
	// Trusted devices have no manifest budget.
	trusted := madeUpSender(t, b, true)
	if resp, ok := precheck(b, trusted, protocol.MaxOfferBytes); !ok {
		t.Errorf("precheck of a trusted offer: %+v", resp)
	}
	mustPrompt(t, b, trusted, manyEntries(1000))
	// Declining a prompt frees its share.
	if err := b.m.Decline(first); err != nil {
		t.Fatal(err)
	}
	if resp, ok := precheck(b, s4, cost); !ok {
		t.Errorf("precheck after a decline: %+v", resp)
	}
	mustPrompt(t, b, s4, files)
	mustBeBusy(t, b, s4, manyEntries(1))
}

// The default budget is 64 MiB of manifest. Offers whose entries share
// one long path are cheap to build but count in full.
func TestUntrustedManifestByteBudgetDefault(t *testing.T) {
	tn := newNet(t)
	b := tn.add("Bravo")
	if b.m.pendingByteBudget != 64<<20 || b.m.pendingEntryBudget != 2*protocol.MaxFiles {
		t.Fatalf("budgets: %d bytes, %d entries", b.m.pendingByteBudget, b.m.pendingEntryBudget)
	}
	long := "Folder/" + strings.Repeat("x", 993) // 1000 bytes
	files := make([]protocol.FileEntry, 16000)
	for i := range files {
		files[i] = protocol.FileEntry{Path: long, Size: 1}
	}
	cost := manifestCost(files) // 16,768,000: four fit into 64 MiB, five don't
	var senders []string
	for i := range 4 {
		if i%2 == 0 {
			senders = append(senders, madeUpSender(t, b, false))
		}
		mustPrompt(t, b, senders[len(senders)-1], files)
	}
	other := madeUpSender(t, b, false)
	if resp, ok := precheck(b, other, 63<<20); ok || resp.Status != protocol.StatusBusy {
		t.Errorf("precheck of a 63 MiB offer with %d bytes held: %v %+v", 4*cost, ok, resp)
	}
	if _, ok := precheck(b, other, 64<<20-4*cost); !ok {
		t.Error("precheck of an offer that fits the rest of the budget")
	}
	if _, ok := precheck(b, other, 1<<63-1); ok {
		t.Error("precheck of an absurd Content-Length")
	}
	mustBeBusy(t, b, other, files)
	if n := b.m.PendingCount(); n != 4 {
		t.Errorf("%d prompts, want 4", n)
	}
}

// PrecheckOffer answers what HandleOffer would answer about the receive mode,
// before the offer is read, with the usual reasons; offers that will be accepted
// automatically are never busy; it is busy while the manager closes. Its log lines
// are rate limited.
func TestPrecheckOffer(t *testing.T) {
	friend, stranger := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	pol := &fakePolicy{mode: protocol.ReceiveEveryone, auto: true, trusted: map[string]bool{friend: true}}
	var mu sync.Mutex
	var logs []string
	m := NewManager(Options{
		Policy: pol,
		Self:   func() protocol.DeviceInfo { return protocol.DeviceInfo{Name: "Bravo"} },
		Logf: func(f string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			logs = append(logs, f)
		},
	})
	defer m.Close()
	declined := func(reason string) protocol.OfferResponse {
		return protocol.OfferResponse{Status: protocol.StatusDeclined, Reason: reason}
	}
	ok := protocol.OfferResponse{}
	for _, tc := range []struct {
		mode             protocol.ReceiveMode
		friend, stranger protocol.OfferResponse
	}{
		{protocol.ReceiveEveryone, ok, ok},
		{protocol.ReceiveTrusted, ok, declined(reasonTrustedOnly("Bravo"))},
		{protocol.ReceiveOff, declined(reasonNotReceiving("Bravo")), declined(reasonNotReceiving("Bravo"))},
		{"sideways", declined(reasonNotReceiving("Bravo")), declined(reasonNotReceiving("Bravo"))},
	} {
		pol.set(func(p *fakePolicy) { p.mode = tc.mode })
		for _, who := range []struct {
			id   string
			want protocol.OfferResponse
		}{{friend, tc.friend}, {stranger, tc.stranger}} {
			resp, admitted := m.PrecheckOffer(who.id, "192.0.2.9:40000", protocol.MaxOfferBytes)
			if admitted != (who.want == ok) || resp != who.want {
				t.Errorf("mode %q, sender %.4s: %v %+v, want %+v", tc.mode, who.id, admitted, resp, who.want)
			}
		}
	}
	mu.Lock()
	if n := len(logs); n != 1 {
		t.Errorf("%d log lines for 5 offers turned down, want 1", n)
	}
	mu.Unlock()

	// Without a policy nothing is received.
	m2 := NewManager(Options{Self: func() protocol.DeviceInfo { return protocol.DeviceInfo{Name: "Bravo"} }})
	defer m2.Close()
	if resp, admitted := m2.PrecheckOffer(stranger, "192.0.2.9:40000", 10); admitted || resp != declined(reasonNotReceiving("Bravo")) {
		t.Errorf("without a policy: %v %+v", admitted, resp)
	}

	// Shutting down: busy, even for offers that would be accepted automatically.
	pol.set(func(p *fakePolicy) { p.mode = protocol.ReceiveEveryone })
	m.Close()
	for _, id := range []string{friend, stranger} {
		if resp, admitted := m.PrecheckOffer(id, "192.0.2.9:40000", 10); admitted || resp.Status != protocol.StatusBusy || resp.Reason != reasonBusy("Bravo") {
			t.Errorf("after Close, sender %.4s: %v %+v", id, admitted, resp)
		}
	}
}

// OnPeerContact (discovery learns the sender's address) is called only for offers
// that were admitted: shown as a prompt or accepted.
func TestOnPeerContactOnlyForAdmittedOffers(t *testing.T) {
	friend, stranger, other := strings.Repeat("ab", 32), strings.Repeat("cd", 32), strings.Repeat("ef", 32)
	pol := &fakePolicy{dir: t.TempDir(), mode: protocol.ReceiveEveryone, auto: true, trusted: map[string]bool{friend: true}}
	var mu sync.Mutex
	var contacts []string
	m := NewManager(Options{
		Policy: pol, DecisionTimeout: time.Hour,
		Self: func() protocol.DeviceInfo { return protocol.DeviceInfo{Name: "Bravo"} },
		OnPeerContact: func(info protocol.DeviceInfo, ip string) {
			mu.Lock()
			defer mu.Unlock()
			contacts = append(contacts, info.ID[:4]+"@"+ip)
		},
	})
	defer m.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	text := func(from string) *protocol.Offer {
		return &protocol.Offer{TransferID: protocol.NewID(), Sender: protocol.DeviceInfo{ID: from, Name: "X"},
			Kind: protocol.KindText, Text: "hi"}
	}
	offer := func(from string, o *protocol.Offer) (int, protocol.Status) {
		code, resp := m.HandleOffer(ctx, from, "192.0.2.1:1", o)
		return code, resp.Status
	}
	prompt := func(from string, o *protocol.Offer) {
		t.Helper()
		go m.HandleOffer(ctx, from, "192.0.2.2:2", o)
		go revealDirect(m, from, o.TransferID, ctx.Done())
		waitFor(t, 10*time.Second, "prompt", func() bool {
			s, ok := m.Get(o.TransferID)
			return ok && s.State == StatePending
		})
	}
	turnedDown := func(what string, code int, st protocol.Status, wantCode int, want protocol.Status) {
		t.Helper()
		if code != wantCode || st != want {
			t.Errorf("%s: %d %s, want %d %s", what, code, st, wantCode, want)
		}
	}

	bad := text(stranger)
	bad.TransferID = "nope"
	code, st := offer(stranger, bad)
	turnedDown("invalid offer", code, st, http.StatusBadRequest, protocol.StatusError)
	code, st = offer(other, text(stranger))
	turnedDown("sender mismatch", code, st, http.StatusForbidden, protocol.StatusError)
	pol.set(func(p *fakePolicy) { p.mode = protocol.ReceiveOff })
	code, st = offer(stranger, text(stranger))
	turnedDown("receiving off", code, st, http.StatusOK, protocol.StatusDeclined)
	pol.set(func(p *fakePolicy) { p.mode = protocol.ReceiveEveryone })
	huge := &protocol.Offer{TransferID: protocol.NewID(), Sender: protocol.DeviceInfo{ID: stranger}, Kind: protocol.KindFiles,
		Files: []protocol.FileEntry{{Path: "huge.bin", Size: 1 << 60}}, TotalSize: 1 << 60}
	code, st = offer(stranger, huge)
	turnedDown("no space", code, st, http.StatusOK, protocol.StatusDeclined)

	first := text(stranger)
	prompt(stranger, first) // admitted: contact
	code, st = offer(stranger, &protocol.Offer{TransferID: first.TransferID, Sender: first.Sender, Kind: first.Kind, Text: first.Text})
	turnedDown("duplicate", code, st, http.StatusConflict, protocol.StatusError)
	prompt(stranger, text(stranger)) // admitted: contact
	code, st = offer(stranger, text(stranger))
	turnedDown("third prompt", code, st, http.StatusOK, protocol.StatusBusy)
	early := text(other)
	m.HandleCancel(other, early.TransferID)
	code, st = offer(other, early)
	turnedDown("cancelled in advance", code, st, http.StatusOK, protocol.StatusCancelled)
	code, st = offer(friend, text(friend)) // auto-accepted: contact
	turnedDown("trusted", code, st, http.StatusOK, protocol.StatusAccepted)

	// A prompt's contact comes right after it shows (once its verification ended), so
	// it may come after a later offer's.
	want := []string{"abab@192.0.2.1", "cdcd@192.0.2.2", "cdcd@192.0.2.2"}
	waitFor(t, 10*time.Second, "contacts", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(contacts) >= len(want)
	})
	time.Sleep(50 * time.Millisecond) // no more
	mu.Lock()
	defer mu.Unlock()
	got := slices.Sorted(slices.Values(contacts))
	if !slices.Equal(got, want) {
		t.Errorf("contacts %q, want %q", got, want)
	}
}
