package transfer

import (
	"context"
	"slices"
	"sync/atomic"
	"time"

	"chimeralink/internal/fsutil"
	"chimeralink/internal/protocol"
)

// xfer is the manager's internal record of one transfer.
//
// The manifest (files, sources and, for browser uploads, slots and supplied) can
// hold up to protocol.MaxFiles entries, so a record keeps it only while something
// may still read it:
//
//   - It is set before the transfer is published in Manager.transfers, except for
//     SendPaths transfers, whose runSend goroutine sets it under Manager.mu when
//     preparing finishes.
//   - Without Manager.mu it is read only by the goroutine that drives the transfer:
//     runSend for an outgoing transfer (the upload body reads it under sendBody.mu
//     until runSend releases the body), and HandleUpload for an incoming one, from
//     the moment beginUpload set x.uploading. Everyone else reads it under
//     Manager.mu.
//   - It is dropped (set to nil under Manager.mu) as soon as nothing will read it
//     again: by runSend when it returns, by HandleUpload when the receive pipeline
//     returned, and by transitionLocked (endVerifyLocked for an offer that ends
//     while it waits for its verification nonce) when an incoming transfer ends
//     before its upload started (no upload can start after that). The text of an
//     incoming text offer that ends without being accepted is dropped there too.
//
// Snapshots and history never contain the manifest, only the first
// maxItemSummaries top-level items (items) and their total number (itemCount).
type xfer struct {
	// Immutable once the transfer is published in Manager.transfers (or registered in
	// Manager.verifying).
	id        string
	dir       Direction
	kind      protocol.TransferKind
	peer      PeerRef
	peerInfo  protocol.DeviceInfo // incoming: cleaned sender info (for Policy.Trust)
	createdAt time.Time
	browser   bool
	trusted   bool          // in: the sender was trusted when the offer arrived
	cost      int64         // in: manifestCost of the offered files (pending budgets)
	doneCh    chan struct{} // closed when the transfer reaches a terminal state
	decided   chan struct{} // incoming: closed when it leaves the pending state
	// Verification code (protocol.SASCode) of an incoming offer that the user decides
	// on: this device's nonce and its commitment, which the sender gets first (the
	// sender's nonce is never kept; an outgoing transfer keeps neither).
	sasNonce  string
	sasCommit string
	verified  chan struct{} // incoming, prompted: closed when the verification ended (see Manager.verifying)

	// Manifest and summary. Set before publication, except for SendPaths transfers
	// where the sender goroutine sets them (under Manager.mu) when preparing
	// finishes. files, sources, slots, supplied and (incoming) text follow the
	// ownership rules above.
	files      []protocol.FileEntry
	sources    []fsutil.Source
	text       string
	items      []protocol.ItemSummary // at most maxItemSummaries
	itemCount  int                    // number of top-level items
	fileCount  int
	totalBytes int64

	doneBytes atomic.Int64

	// Guarded by Manager.mu.
	state        State
	reason       string                   // friendly, for the local UI
	rev          uint64                   // revision of the latest event
	respStatus   protocol.Status          // incoming: status reported to the sender
	peerReason   string                   // incoming: reason reported to the sender…
	peerReasonOf func(self string) string // …or built from our name when answering
	verifyCode   string                   // the verification code, once both devices know it ("" otherwise)
	verifyOK     bool                     // incoming: the sender revealed its nonce, so the prompt shows its code
	decideBy     time.Time                // incoming prompt: when it times out unless the user decides (set when it shows)
	keepExec     bool                     // incoming: accepted from a trusted sender, so executable bits are kept
	autoAccepted bool
	unaccepted   bool // incoming: ended declined/cancelled/failed straight from pending (never accepted)
	savedPaths   []string
	updatedAt    time.Time
	finishedAt   *time.Time
	bps          float64
	token        string             // incoming: upload token
	uploading    bool               // incoming: the upload request has started
	placing      bool               // incoming: all data arrived, moving into place
	startTimer   *time.Timer        // incoming: "sender never started" watchdog
	abort        func()             // incoming: unblocks the upload body
	ctx          context.Context    // outgoing: lifetime of the send
	cancel       context.CancelFunc // cancels ctx (outgoing) / the upload (incoming)
	addr         string             // outgoing: address the offer went to
	offerSent    bool               // outgoing: the receiver may know this transfer
	stopUpload   context.CancelFunc // outgoing: closes the running upload request (see cancelUpload)
	slots        map[int]chan *supply
	supplied     map[int]bool
}

func newXfer(id string, dir Direction, kind protocol.TransferKind, p PeerRef) *xfer {
	now := time.Now()
	return &xfer{
		id:        id,
		dir:       dir,
		kind:      kind,
		peer:      p,
		createdAt: now,
		updatedAt: now,
		items:     []protocol.ItemSummary{},
		doneCh:    make(chan struct{}),
	}
}

// setItems keeps the first maxItemSummaries top-level items (in a new slice, so a
// huge summary is not retained) and their total number. Only called before
// publication or by the goroutine that owns the manifest, under Manager.mu.
func (x *xfer) setItems(all []protocol.ItemSummary) {
	x.itemCount = len(all)
	x.items = capItems(all)
}

// capItems returns a copy of the first maxItemSummaries items (never nil).
func capItems(items []protocol.ItemSummary) []protocol.ItemSummary {
	out := make([]protocol.ItemSummary, min(len(items), maxItemSummaries))
	copy(out, items)
	return out
}

// dropManifestLocked forgets the manifest once nothing will read it again (see the
// ownership rules on xfer). Caller holds Manager.mu.
func (x *xfer) dropManifestLocked() {
	x.files, x.sources, x.slots, x.supplied = nil, nil, nil, nil
}

// dropManifest is dropManifestLocked for callers that do not hold Manager.mu.
func (m *Manager) dropManifest(x *xfer) {
	m.mu.Lock()
	x.dropManifestLocked()
	m.mu.Unlock()
}

// unsolicitedLocked reports whether x is an offer from an untrusted device that
// ended without being accepted; at most maxKeptUnaccepted of them are remembered.
// Caller holds Manager.mu.
func (x *xfer) unsolicitedLocked() bool {
	return x.dir == Incoming && !x.trusted && x.unaccepted
}

// setPeerOutcome records the status and reason reported to the sender of an
// incoming transfer. Caller holds Manager.mu.
func (x *xfer) setPeerOutcome(st protocol.Status, reason string) {
	x.respStatus, x.peerReason, x.peerReasonOf = st, reason, nil
}

// setPeerOutcomeSelf is setPeerOutcome for reasons that name this device; the name
// is filled in when a response is built (on a peer-server goroutine), so methods the
// app calls (Decline, Cancel, Close) never call back into the app's Self function.
func (x *xfer) setPeerOutcomeSelf(st protocol.Status, reason func(self string) string) {
	x.respStatus, x.peerReason, x.peerReasonOf = st, "", reason
}

// peerReasonLocked returns the reason to report to the sender. Caller holds
// Manager.mu.
func (x *xfer) peerReasonLocked(selfName string) string {
	if x.peerReasonOf != nil {
		return x.peerReasonOf(selfName)
	}
	return x.peerReason
}

// snapshotLocked returns a deep copy of x's state. Caller holds Manager.mu.
func (x *xfer) snapshotLocked() Snapshot {
	s := Snapshot{
		ID:            x.id,
		Direction:     x.dir,
		Kind:          x.kind,
		State:         x.state,
		Reason:        x.reason,
		Peer:          x.peer,
		Items:         slices.Clone(x.items),
		ItemCount:     x.itemCount,
		FileCount:     x.fileCount,
		TotalBytes:    x.totalBytes,
		DoneBytes:     x.doneBytes.Load(),
		BytesPerSec:   x.bps,
		SavedPaths:    slices.Clone(x.savedPaths),
		VerifyCode:    x.verifyCode,
		AutoAccepted:  x.autoAccepted,
		Trusted:       x.trusted,
		BrowserUpload: x.browser,
		CreatedAt:     x.createdAt,
		UpdatedAt:     x.updatedAt,
		Rev:           x.rev,
	}
	if s.Items == nil {
		s.Items = []protocol.ItemSummary{}
	}
	if x.kind == protocol.KindText && (x.dir == Outgoing || x.state == StateDone) {
		s.Text = x.text
	}
	if x.finishedAt != nil {
		t := *x.finishedAt
		s.FinishedAt = &t
	}
	return s
}

// transitionLocked moves x to state st and queues the event. Terminal states are
// final: it returns false (and changes nothing) if x already is terminal. Entering a
// terminal state stops x's timers, cancels its context, unblocks its upload, drops
// what an incoming transfer no longer needs and closes doneCh. Caller holds m.mu
// and, if the new state is terminal, must call m.afterTerminal after unlocking.
func (m *Manager) transitionLocked(x *xfer, st State, reason string) bool {
	if x.state.Terminal() {
		return false
	}
	prev := x.state
	now := time.Now()
	x.state = st
	x.reason = reason
	x.updatedAt = now
	if prev == StatePending && x.decided != nil {
		close(x.decided)
	}
	if st.Terminal() {
		x.finishedAt = &now
		x.bps = 0
		if st == StateDone {
			x.doneBytes.Store(x.totalBytes)
		}
		if x.startTimer != nil {
			x.startTimer.Stop()
		}
		if x.cancel != nil {
			x.cancel()
		}
		if x.abort != nil {
			x.abort()
		}
		if x.dir == Incoming {
			// Only an offer that ends straight from the prompt without being accepted
			// (declined, cancelled, timed out or failed) counts as unaccepted; a text
			// accepted from the prompt goes from pending to done and is real history.
			x.unaccepted = prev == StatePending && st != StateDone
			if !x.uploading {
				// No upload started, and none can start now: nothing reads the
				// manifest any more.
				x.dropManifestLocked()
			}
			if x.kind == protocol.KindText && st != StateDone {
				x.text = "" // unsolicited text that was never accepted is not kept
			}
		}
		close(x.doneCh)
	}
	m.publishLocked(x, prev, false)
	return true
}

// publishLocked gives x a new revision (Snapshot.Rev: a manager-wide counter, so it
// grows with every event of every transfer) and queues an event with its snapshot.
// Caller holds m.mu.
func (m *Manager) publishLocked(x *xfer, prev State, progress bool) {
	m.rev++
	x.rev = m.rev
	m.queueEventLocked(Event{Transfer: x.snapshotLocked(), PrevState: prev, Progress: progress})
}

// finish moves x to a terminal state (if it is not terminal yet) and persists history.
func (m *Manager) finish(x *xfer, st State, reason string) bool {
	m.mu.Lock()
	ok := m.transitionLocked(x, st, reason)
	m.mu.Unlock()
	if ok {
		m.afterTerminal()
	}
	return ok
}

// afterTerminal runs after a transfer became terminal: it bounds the number of
// remembered transfers (see keptLocked) and rewrites history. Must be called
// without m.mu held.
func (m *Manager) afterTerminal() {
	m.mu.Lock()
	_, drop := m.keptLocked()
	for _, x := range drop {
		delete(m.transfers, x.id)
	}
	m.mu.Unlock()
	m.saveHistory()
}

// keptLocked splits the finished transfers into those to remember (newest first)
// and those to forget: of the offers from untrusted devices that ended without
// being accepted only the newest maxKeptUnaccepted are kept, and at most maxKept
// finished transfers in all. Caller holds m.mu.
func (m *Manager) keptLocked() (keep, drop []*xfer) {
	finished := m.sortedLocked(func(x *xfer) bool { return x.state.Terminal() })
	unsolicited := 0
	for _, x := range finished {
		if x.unsolicitedLocked() {
			if unsolicited++; unsolicited > maxKeptUnaccepted {
				drop = append(drop, x)
				continue
			}
		}
		if len(keep) >= maxKept {
			drop = append(drop, x)
			continue
		}
		keep = append(keep, x)
	}
	return keep, drop
}

// queueEventLocked appends ev to the event queue and makes sure a dispatcher runs.
// Events are delivered in queue order by at most one goroutine at a time, outside
// any Manager lock. Caller holds m.mu.
func (m *Manager) queueEventLocked(ev Event) {
	if m.opts.OnEvent == nil {
		return
	}
	m.evQueue = append(m.evQueue, ev)
	if m.evRunning {
		return
	}
	m.evRunning = true
	m.evIdle = make(chan struct{})
	go m.dispatchEvents(m.evIdle)
}

func (m *Manager) dispatchEvents(idle chan struct{}) {
	for {
		m.mu.Lock()
		batch := m.evQueue
		m.evQueue = nil
		if len(batch) == 0 {
			m.evRunning = false
			close(idle)
			m.mu.Unlock()
			return
		}
		m.mu.Unlock()
		for _, ev := range batch {
			m.opts.OnEvent(ev)
		}
	}
}

// waitEvents waits up to d for queued events to be delivered.
func (m *Manager) waitEvents(d time.Duration) {
	m.mu.Lock()
	running, idle := m.evRunning, m.evIdle
	m.mu.Unlock()
	if !running || d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-idle:
	case <-t.C:
	}
}
