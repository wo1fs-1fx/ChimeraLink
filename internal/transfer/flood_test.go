package transfer

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"chimeralink/internal/identity"
	"chimeralink/internal/peer"
	"chimeralink/internal/protocol"
)

// manyEntries returns n top-level file entries of 1 byte each (8-byte names).
func manyEntries(n int) []protocol.FileEntry {
	files := make([]protocol.FileEntry, n)
	for i := range files {
		files[i] = protocol.FileEntry{Path: fmt.Sprintf("f%07d", i), Size: 1}
	}
	return files
}

// stranger is a device nobody trusts, with its own identity and peer client.
type stranger struct {
	id     *identity.Identity
	client *peer.Client
}

func newStranger(t *testing.T) *stranger {
	t.Helper()
	id, err := identity.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &stranger{id: id, client: peer.NewClient(id)}
	t.Cleanup(s.client.CloseIdle)
	return s
}

func (s *stranger) offer(files []protocol.FileEntry) protocol.Offer {
	var total int64
	for _, f := range files {
		total += f.Size
	}
	return protocol.Offer{
		TransferID: protocol.NewID(),
		Sender:     protocol.DeviceInfo{ID: s.id.ID, Name: "Stranger", Platform: protocol.PlatformLinux, Protocol: protocol.Version},
		Kind:       protocol.KindFiles, Files: files, TotalSize: total,
	}
}

// offerOver sends offer to n over TLS in the background and plays the sender's part of
// the verification, as a sender does; cancelling ctx hangs up. The Offer call's error
// arrives on the returned channel.
func (s *stranger) offerOver(ctx context.Context, n *node, offer protocol.Offer) <-chan error {
	addr := "127.0.0.1:" + strconv.Itoa(n.port)
	done := make(chan error, 1)
	go func() {
		_, err := s.client.Offer(ctx, addr, n.id.ID, &offer)
		done <- err
	}()
	go revealOver(s.client, addr, n.id.ID, s.id.ID, offer.TransferID, ctx.Done())
	return done
}

// offerAndHangUp sends offer to n over TLS, waits until n shows the prompt and then
// drops the connection (the sender "hangs up"); n must record it as cancelled.
func (s *stranger) offerAndHangUp(t *testing.T, n *node, offer protocol.Offer) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := s.offerOver(ctx, n, offer)
	n.waitState(t, offer.TransferID, StatePending)
	cancel()
	<-done
	if got := n.waitTerminal(t, offer.TransferID); got.State != StateCancelled {
		t.Fatalf("hung-up offer: %s %q", got.State, got.Reason)
	}
}

// directHangUp feeds an offer from a made-up device straight to n's manager (no TLS:
// fast enough for hundreds) and hangs up once the prompt shows.
func directHangUp(t *testing.T, n *node, files []protocol.FileEntry) string {
	t.Helper()
	sid := hex.EncodeToString(randBytes(t, 32))
	offer := protocol.Offer{
		TransferID: protocol.NewID(), Sender: protocol.DeviceInfo{ID: sid, Name: "Spam"},
		Kind: protocol.KindFiles, Files: files, TotalSize: int64(len(files)),
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		code, _ := n.m.HandleOffer(ctx, sid, "192.0.2.7:40000", &offer)
		done <- code
	}()
	go revealDirect(n.m, sid, offer.TransferID, ctx.Done())
	n.waitState(t, offer.TransferID, StatePending)
	cancel()
	if code := <-done; code != http.StatusOK {
		t.Fatalf("offer answered %d", code)
	}
	return offer.TransferID
}

// retained returns the manifest entries, sources and text bytes that n's manager
// still holds for finished transfers.
func retained(n *node) (entries, textBytes int) {
	n.m.mu.Lock()
	defer n.m.mu.Unlock()
	for _, x := range n.m.transfers {
		if x.state.Terminal() {
			entries += len(x.files) + len(x.sources)
			if x.dir == Incoming && x.state != StateDone {
				textBytes += len(x.text)
			}
		}
	}
	return entries, textBytes
}

// A LAN device floods the receiver with large offers from fresh identities and
// hangs up on each one. Memory, List, the SSE hello and history.json stay bounded,
// and the user's earlier history survives (also across a restart).
func TestOfferFloodStaysBounded(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	// Every offer of the flood is a prompt that its sender takes back; their places
	// would stay taken until they time out (see Manager.abandoned, tested in
	// TestAbandonedPromptsKeepTheirPlace) and turn most of the flood away as busy, so
	// they don't here: this test is about memory and history.
	b.m.holdAbandoned = false

	// The user's real history first.
	var normal []string
	f := writeTestFile(t, filepath.Join(a.root, "report.pdf"), randBytes(t, 10_000), 0o644, time.Time{})
	for i := range 3 {
		var id string
		var err error
		if i == 1 {
			id, err = a.m.SendText(b.id.ID, "real note")
		} else {
			id, err = a.m.SendPaths(b.id.ID, []string{f})
		}
		if err != nil {
			t.Fatal(err)
		}
		if s := b.waitTerminal(t, id); s.State != StateDone {
			t.Fatalf("normal transfer %d: %s %q", i, s.State, s.Reason)
		}
		normal = append(normal, id)
	}
	// One unsolicited text from a stranger that is never accepted.
	{
		s := newStranger(t)
		text := protocol.Offer{TransferID: protocol.NewID(), Kind: protocol.KindText, Text: strings.Repeat("spam ", 1000),
			Sender: protocol.DeviceInfo{ID: s.id.ID, Name: "Stranger"}}
		s.offerAndHangUp(t, b, text)
	}

	// The flood: large offers over TLS from fresh identities that hang up…
	const tlsFlood, entries = 25, 5000
	var flood []string
	for range tlsFlood {
		s := newStranger(t)
		offer := s.offer(manyEntries(entries))
		s.offerAndHangUp(t, b, offer)
		flood = append(flood, offer.TransferID)
	}
	// …and, to go beyond maxKept, many more small ones.
	for range maxKept {
		flood = append(flood, directHangUp(t, b, manyEntries(3)))
	}

	list := b.m.List()
	var floodKept []string
	for _, s := range list {
		if len(s.Items) > maxItemSummaries {
			t.Errorf("%.8s lists %d items", s.ID, len(s.Items))
		}
		if slices.Contains(flood, s.ID) {
			floodKept = append(floodKept, s.ID)
		}
	}
	if len(floodKept) != maxKeptUnaccepted {
		t.Errorf("List keeps %d unaccepted offers, want %d", len(floodKept), maxKeptUnaccepted)
	}
	if want := flood[len(flood)-maxKeptUnaccepted:]; !sameSet(floodKept, want) {
		t.Errorf("List keeps other offers than the newest %d", maxKeptUnaccepted)
	}
	for _, id := range normal {
		if s, ok := b.m.Get(id); !ok || s.State != StateDone {
			t.Errorf("normal transfer %.8s lost: %v %s", id, ok, s.State)
		}
	}
	if n := len(list); n > len(normal)+maxKeptUnaccepted {
		t.Errorf("List has %d transfers, want at most %d", n, len(normal)+maxKeptUnaccepted)
	}
	if ent, text := retained(b); ent != 0 || text != 0 {
		t.Errorf("finished transfers still hold %d manifest entries and %d bytes of unaccepted text", ent, text)
	}
	b.m.mu.Lock()
	recorded := len(b.m.transfers)
	b.m.mu.Unlock()
	if recorded > len(normal)+maxKeptUnaccepted {
		t.Errorf("the manager remembers %d transfers", recorded)
	}
	hello, _ := json.Marshal(list)
	if len(hello) > 128<<10 {
		t.Errorf("transfers JSON (SSE hello) is %d bytes", len(hello))
	}
	fi, err := os.Stat(b.m.opts.HistoryFile)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() > 128<<10 {
		t.Errorf("history.json is %d bytes", fi.Size())
	}
	// A big offer that was kept still reports its real size.
	if s, ok := b.m.Get(flood[tlsFlood-1]); ok && (s.ItemCount != entries || len(s.Items) != maxItemSummaries) {
		t.Errorf("kept offer: %d items listed of %d", len(s.Items), s.ItemCount)
	}

	// After a restart: the same bounded set, the user's history intact.
	m2 := NewManager(Options{Identity: b.id, HistoryFile: b.m.opts.HistoryFile, Policy: b.pol})
	t.Cleanup(m2.Close)
	var reloadedFlood int
	for _, s := range m2.List() {
		if slices.Contains(flood, s.ID) {
			reloadedFlood++
		}
		if len(s.Items) > maxItemSummaries {
			t.Errorf("reloaded %.8s lists %d items", s.ID, len(s.Items))
		}
	}
	if reloadedFlood > maxKeptUnaccepted {
		t.Errorf("reloaded history keeps %d unaccepted offers", reloadedFlood)
	}
	for _, id := range normal {
		if _, ok := m2.Get(id); !ok {
			t.Errorf("normal transfer %.8s missing after a restart", id)
		}
	}
}

func sameSet(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// Undecided offers from untrusted devices may hold at most
// 2*protocol.MaxFiles manifest entries together; beyond that an offer is answered
// busy (trusted devices are not affected).
func TestPendingManifestBudget(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	b.trust(a)
	addr := "127.0.0.1:" + strconv.Itoa(b.port)

	// Two strangers offer protocol.MaxFiles entries each and wait for an answer.
	var pending []protocol.Offer
	for range 2 {
		s := newStranger(t)
		offer := s.offer(manyEntries(protocol.MaxFiles))
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		s.offerOver(ctx, b, offer)
		b.waitState(t, offer.TransferID, StatePending)
		pending = append(pending, offer)
	}
	// The budget is used up: a third stranger is told the receiver is busy, even for
	// a single file.
	s3 := newStranger(t)
	small := s3.offer(manyEntries(1))
	resp, err := s3.client.Offer(context.Background(), addr, b.id.ID, &small)
	if err != nil || resp.Status != protocol.StatusBusy || resp.Reason != reasonBusy("Bravo") {
		t.Errorf("offer beyond the budget: %+v, %v", resp, err)
	}
	if _, ok := b.m.Get(small.TransferID); ok {
		t.Error("the refused offer was recorded")
	}
	// A trusted device is not affected.
	f := writeTestFile(t, filepath.Join(a.root, "ok.txt"), []byte("ok"), 0o644, time.Time{})
	id, err := a.m.SendPaths(b.id.ID, []string{f})
	if err != nil {
		t.Fatal(err)
	}
	if s := a.waitTerminal(t, id); s.State != StateDone {
		t.Errorf("trusted sender: %s %q", s.State, s.Reason)
	}
	// Declining one prompt frees its share (and its manifest).
	if err := b.m.Decline(pending[0].TransferID); err != nil {
		t.Fatal(err)
	}
	if ent, _ := retained(b); ent != 0 {
		t.Errorf("declined offer still holds %d entries", ent)
	}
	small = s3.offer(manyEntries(1))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s3.offerOver(ctx, b, small)
	b.waitState(t, small.TransferID, StatePending)
	for _, id := range []string{pending[1].TransferID, small.TransferID} {
		if err := b.m.Decline(id); err != nil {
			t.Error(err)
		}
	}
}

// A transfer's manifest is kept only while something can still read it, and
// unsolicited text that was never accepted is not kept.
func TestManifestIsDropped(t *testing.T) {
	tn := newNet(t)
	a, b := tn.add("Alpha"), tn.add("Bravo")
	held := func(n *node, id string) (files, sources int, text string, maps bool) {
		n.m.mu.Lock()
		defer n.m.mu.Unlock()
		x := n.m.transfers[id]
		return len(x.files), len(x.sources), x.text, x.slots != nil || x.supplied != nil
	}
	dropped := func(n *node, id string) {
		t.Helper()
		waitFor(t, 10*time.Second, n.name+": manifest of "+id[:8]+" dropped", func() bool {
			f, s, _, maps := held(n, id)
			return f == 0 && s == 0 && !maps
		})
	}

	// Accepted and received: both sides drop it once the pipeline finished.
	src := filepath.Join(a.root, "Folder")
	writeTestFile(t, filepath.Join(src, "a.txt"), []byte("a"), 0o644, time.Time{})
	writeTestFile(t, filepath.Join(src, "b.txt"), []byte("b"), 0o644, time.Time{})
	id, err := a.m.SendPaths(b.id.ID, []string{src})
	if err != nil {
		t.Fatal(err)
	}
	b.waitState(t, id, StatePending)
	if f, _, _, _ := held(b, id); f != 3 {
		t.Errorf("pending offer holds %d entries, want 3", f)
	}
	if err := b.m.Accept(id, false); err != nil {
		t.Fatal(err)
	}
	if s := b.waitTerminal(t, id); s.State != StateDone || s.ItemCount != 1 || s.FileCount != 2 {
		t.Fatalf("receiver: %+v", s)
	}
	a.waitTerminal(t, id)
	dropped(a, id)
	dropped(b, id)

	// Declined: dropped at once.
	id, err = a.m.SendPaths(b.id.ID, []string{src})
	if err != nil {
		t.Fatal(err)
	}
	b.waitState(t, id, StatePending)
	if err := b.m.Decline(id); err != nil {
		t.Fatal(err)
	}
	dropped(b, id)
	a.waitTerminal(t, id)
	dropped(a, id)

	// Unaccepted text: the text is not kept (the sender keeps its own).
	id, err = a.m.SendText(b.id.ID, "never accepted")
	if err != nil {
		t.Fatal(err)
	}
	b.waitState(t, id, StatePending)
	if err := a.m.Cancel(id); err != nil {
		t.Fatal(err)
	}
	b.waitTerminal(t, id)
	if _, _, text, _ := held(b, id); text != "" {
		t.Errorf("receiver keeps unaccepted text %q", text)
	}
	if s, _ := a.m.Get(id); s.Text != "never accepted" {
		t.Errorf("sender's own text: %q", s.Text)
	}

	// Browser upload: the hand-over maps go too, and a late supply is refused.
	b.trust(a)
	id, err = a.m.SendBrowser(b.id.ID, []protocol.FileEntry{{Path: "w.txt", Size: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.m.SupplyBrowserFile(context.Background(), id, 0, strings.NewReader("hi")); err != nil {
		t.Fatal(err)
	}
	if s := a.waitTerminal(t, id); s.State != StateDone {
		t.Fatalf("browser send: %s %q", s.State, s.Reason)
	}
	dropped(a, id)
	if err := a.m.SupplyBrowserFile(context.Background(), id, 0, strings.NewReader("hi")); err == nil || !strings.Contains(err.Error(), "ended") {
		t.Errorf("supply after the end: %v", err)
	}
}

// History written before item lists were capped is capped on load, item_count
// is filled in, and only maxKeptUnaccepted unaccepted offers of untrusted devices
// survive the load.
func TestHistoryLoadCapsOldEntries(t *testing.T) {
	stranger := strings.Repeat("ab", 32)
	friend := strings.Repeat("cd", 32)
	now := time.Now().Add(-time.Hour)
	var snaps []Snapshot
	big := make([]protocol.ItemSummary, 1000)
	for i := range big {
		big[i] = protocol.ItemSummary{Name: "f" + strconv.Itoa(i), Size: 1, Files: 1}
	}
	// 40 hung-up offers from a stranger (as an older version stored them)…
	for i := range 40 {
		snaps = append(snaps, Snapshot{ID: protocol.NewID(), Direction: Incoming, Kind: protocol.KindFiles,
			State: StateCancelled, Reason: "Cancelled by Spam", Peer: PeerRef{ID: stranger, Name: "Spam"},
			Items: big, FileCount: 1000, TotalBytes: 1000, CreatedAt: now.Add(time.Duration(i) * time.Second)})
	}
	// …and the user's transfers, older than all of them.
	var mine []string
	for i := range 5 {
		s := Snapshot{ID: protocol.NewID(), Direction: Incoming, Kind: protocol.KindFiles, State: StateDone,
			Peer: PeerRef{ID: friend, Name: "Friend"}, Trusted: true, Items: big[:80], FileCount: 80,
			TotalBytes: 80, DoneBytes: 80, CreatedAt: now.Add(-time.Duration(i+1) * time.Minute)}
		if i == 4 {
			s.State, s.Trusted, s.Reason = StateCancelled, false, "Cancelled" // untrusted, cancelled mid-way
			s.DoneBytes = 40
		}
		snaps = append(snaps, s)
		mine = append(mine, s.ID)
	}
	data, err := json.Marshal(snaps)
	if err != nil {
		t.Fatal(err)
	}
	// Older versions wrote no item_count.
	data = []byte(strings.ReplaceAll(string(data), `"item_count":0,`, ""))
	path := filepath.Join(t.TempDir(), "history.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	m := NewManager(Options{HistoryFile: path})
	defer m.Close()
	list := m.List()
	if len(list) != maxKeptUnaccepted+len(mine) {
		t.Errorf("loaded %d transfers, want %d", len(list), maxKeptUnaccepted+len(mine))
	}
	for _, id := range mine {
		s, ok := m.Get(id)
		if !ok {
			t.Errorf("transfer %.8s was dropped", id)
			continue
		}
		if len(s.Items) != maxItemSummaries || s.ItemCount != 80 || s.Items[0].Name != "f0" {
			t.Errorf("loaded %d items of %d", len(s.Items), s.ItemCount)
		}
	}
	for _, s := range list {
		if s.Peer.ID == stranger && (len(s.Items) != maxItemSummaries || s.ItemCount != 1000) {
			t.Errorf("stranger's offer: %d items of %d", len(s.Items), s.ItemCount)
		}
	}
}

// A damaged history file keeps the entries before the damage, and an entry of the
// wrong shape is skipped.
func TestHistoryDamagedFile(t *testing.T) {
	good := Snapshot{ID: protocol.NewID(), Direction: Outgoing, Kind: protocol.KindText, State: StateDone,
		Text: "kept", CreatedAt: time.Now()}
	gj, _ := json.Marshal(good)
	path := filepath.Join(t.TempDir(), "history.json")
	data := `[` + string(gj) + `,{"id":5,"state":"done"},` + string(gj[:len(gj)/2])
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	m := NewManager(Options{HistoryFile: path})
	defer m.Close()
	if l := m.List(); len(l) != 1 || l[0].ID != good.ID || l[0].Text != "kept" {
		t.Errorf("loaded %+v", l)
	}
}
