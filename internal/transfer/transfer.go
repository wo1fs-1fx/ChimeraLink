// Package transfer implements the transfer manager: the sender and receiver state
// machines, the on-disk receive pipeline (temp tree → atomic placement), progress
// accounting, decisions, cancellation and history. Manager implements peer.Handler.
//
// Exported API is frozen (docs/SPEC.md §2.3–2.4).
//
// Events are delivered to Options.OnEvent from a single dispatcher goroutine, in the
// order the state changes happened, never while the Manager holds a lock (so OnEvent
// may call Manager methods). Delivery is asynchronous: when a method such as Accept
// returns, its event may not have been delivered yet.
package transfer

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"chimeralink/internal/identity"
	"chimeralink/internal/peer"
	"chimeralink/internal/protocol"
)

// Errors returned by Manager methods (wrap with context as needed; use errors.Is).
var (
	ErrNotFound      = errors.New("transfer not found")
	ErrBadState      = errors.New("transfer is not in a state that allows this")
	ErrUnknownPeer   = errors.New("device is not available")
	ErrNothingToSend = errors.New("nothing to send")
)

// errClosed is returned by Send* after Close.
var errClosed = errors.New("transfer manager is closed")

// Direction of a transfer relative to this device.
type Direction string

const (
	Outgoing Direction = "out"
	Incoming Direction = "in"
)

// State of a transfer.
type State string

const (
	StatePreparing    State = "preparing"    // out: scanning local files
	StateWaiting      State = "waiting"      // out: offer sent, waiting for the receiver
	StatePending      State = "pending"      // in: waiting for the local user to decide
	StateTransferring State = "transferring" // both: bytes flowing (in: accepted, awaiting/receiving data)
	StateDone         State = "done"
	StateDeclined     State = "declined" // out: receiver declined/busy/timeout; in: we declined/timed out
	StateFailed       State = "failed"
	StateCancelled    State = "cancelled"
)

// Terminal reports whether s is a final state.
func (s State) Terminal() bool {
	return s == StateDone || s == StateDeclined || s == StateFailed || s == StateCancelled
}

// valid reports whether s is one of the known states.
func (s State) valid() bool {
	switch s {
	case StatePreparing, StateWaiting, StatePending, StateTransferring,
		StateDone, StateDeclined, StateFailed, StateCancelled:
		return true
	}
	return false
}

// PeerRef identifies the other device of a transfer.
type PeerRef struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	Platform protocol.Platform `json:"platform"`
	Kind     string            `json:"kind,omitempty"`
}

// Snapshot is an immutable copy of a transfer's state; it is the JSON the UI renders.
//
// For incoming text transfers Text is empty until the transfer was accepted (state
// done), so unsolicited text is never shown before the user agreed to receive it.
//
// VerifyCode is the transfer's verification code ("482 913", protocol.SASCode), which
// the user compares with the other device's screen. Incoming: set on every prompt,
// from the moment it shows. Outgoing: set once the receiver asks its user (right after
// it shows the prompt), while the transfer waits for the decision. Empty for
// transfers accepted at once, before the code is known, and in history.
type Snapshot struct {
	ID            string                 `json:"id"`
	Direction     Direction              `json:"direction"`
	Kind          protocol.TransferKind  `json:"kind"`
	State         State                  `json:"state"`
	Reason        string                 `json:"reason,omitempty"` // why declined/failed/cancelled (friendly)
	Peer          PeerRef                `json:"peer"`
	Items         []protocol.ItemSummary `json:"items"`      // the first top-level items (never null; [] for text); at most maxItemSummaries
	ItemCount     int                    `json:"item_count"` // number of top-level items (len(Items) can be smaller); 0 in snapshots written by older versions
	FileCount     int                    `json:"file_count"`
	TotalBytes    int64                  `json:"total_bytes"`
	DoneBytes     int64                  `json:"done_bytes"`
	BytesPerSec   float64                `json:"bytes_per_sec"`         // smoothed
	Text          string                 `json:"text,omitempty"`        // kind == text
	SavedPaths    []string               `json:"saved_paths,omitempty"` // in+done: absolute paths of placed top-level items
	VerifyCode    string                 `json:"verify_code,omitempty"` // protocol.SASCode of the transfer (see above)
	AutoAccepted  bool                   `json:"auto_accepted,omitempty"`
	Trusted       bool                   `json:"trusted,omitempty"`        // in: sender was trusted when the offer arrived
	BrowserUpload bool                   `json:"browser_upload,omitempty"` // out: bytes come from the UI via SupplyBrowserFile
	CreatedAt     time.Time              `json:"created_at"`
	UpdatedAt     time.Time              `json:"updated_at"`
	FinishedAt    *time.Time             `json:"finished_at,omitempty"`
	// Rev orders snapshots of the same transfer: it grows with every event. A client
	// holding a snapshot with Rev r ignores a later-arriving one with a smaller Rev
	// (0 = unknown, never treated as stale).
	Rev uint64 `json:"rev"`
}

// Event is delivered to Options.OnEvent.
type Event struct {
	Transfer  Snapshot
	PrevState State // "" when the transfer was just created
	Progress  bool  // true for throttled progress-only updates (state unchanged)
}

// Policy supplies receive-side settings; implemented by the app over the config store.
// Methods are called on every offer, so they must be cheap and concurrency-safe.
type Policy interface {
	DownloadDir() string
	ReceiveMode() protocol.ReceiveMode
	AutoAcceptTrusted() bool
	IsTrusted(deviceID string) bool
	// Trust marks a device trusted (called by Accept(id, true)).
	Trust(dev protocol.DeviceInfo) error
}

// Options configures a Manager.
type Options struct {
	Identity *identity.Identity
	Client   *peer.Client
	Policy   Policy
	// Self returns this device's current DeviceInfo (name/receive mode may change).
	Self func() protocol.DeviceInfo
	// Lookup returns the current info and candidate addresses ("ip:port", best first)
	// of an online device.
	Lookup func(deviceID string) (info protocol.DeviceInfo, addrs []string, ok bool)
	// OnEvent is called for every state change and for progress updates (≤ 4/s per
	// transfer). It is called from manager goroutines and must not block for long or
	// call back into the Manager synchronously while holding its own locks.
	OnEvent func(Event)
	// OnPeerContact is called (if non-nil) when an authenticated offer was admitted
	// (it shows as a prompt or was accepted), so the app can teach discovery about the
	// sender (remoteIP is the TCP source IP). Offers that are turned down (declined by
	// the receive mode, busy, invalid, duplicate) never reach it. It is called without
	// any Manager lock held.
	OnPeerContact func(info protocol.DeviceInfo, remoteIP string)
	// HistoryFile, if non-empty, persists finished transfers (the last 200, of which
	// at most 20 are offers from untrusted devices that were never accepted; atomic
	// writes). Loaded on start; transfers that were not terminal are restored as
	// failed ("interrupted").
	HistoryFile string
	// DecisionTimeout is how long an incoming offer waits for the user (default 3m).
	DecisionTimeout time.Duration
	// Logf may be nil.
	Logf func(format string, args ...any)
}

// Defaults and limits of the manager.
const (
	defaultDecisionTimeout = 3 * time.Minute
	defaultStartTimeout    = 2 * time.Minute // accepted → first upload byte
	defaultSupplyTimeout   = 2 * time.Minute // browser upload: wait for a file's bytes
	defaultStatusTimeout   = 5 * time.Second // sender asks for the receiver's reason
	defaultCancelTimeout   = 5 * time.Second // best-effort DELETE
	defaultOfferTimeout    = 15 * time.Minute
	// defaultDecisionWait bounds how long a sender whose verification code shows waits
	// for the receiver's decision (the rest of the offer's long-poll). The receiver
	// shows its prompt and starts its decision timeout (defaultDecisionTimeout) before it
	// gives the sender the nonce that completes the code, so an honest receiver has
	// answered by then; the margin covers a slow network. Waiting longer would only keep
	// the code on screen for a device that never answers, while a device in the middle
	// shows prompt after prompt elsewhere, each one another try at matching it.
	defaultDecisionWait = defaultDecisionTimeout + 30*time.Second
	// defaultCancelGrace is how long a receiver whose upload stream broke waits for
	// the sender's DELETE before it records a failure (see failUpload).
	defaultCancelGrace = time.Second
	// defaultVerifyTimeout is how long an offer that the user will decide on waits for
	// its sender's verification nonce (see Manager.verifying); it bounds how long a
	// sender tries to reveal its nonce and get the receiver's too.
	defaultVerifyTimeout = 15 * time.Second
	// A sender asks the receiver for its verification commitment at once, then after
	// sasPollFirst, waiting twice as long each time up to sasPollMax.
	sasPollFirst = 100 * time.Millisecond
	sasPollMax   = time.Second
	// uploadCancelWait bounds how long a sender that cancels a running upload waits
	// for the receiver to acknowledge the DELETE before it closes the stream.
	uploadCancelWait = 2 * time.Second
	// lostCancelTimeout bounds each DELETE that takes back an offer whose connection
	// was lost (one attempt per known address).
	lostCancelTimeout = 2 * time.Second
	closeWait         = 3 * time.Second

	// Prompts from trusted devices and from everyone else are limited separately, so
	// prompts from untrusted devices never make a trusted device's offer busy: each
	// class may have maxPending pending prompts, at most maxPendingPerSender of them
	// from one sender. A prompt from an untrusted device that its sender takes back
	// before the user decided keeps its place among them until it would have timed
	// out (see Manager.abandoned).
	maxPending          = 8
	maxPendingPerSender = 2
	maxKept             = 200 // finished transfers kept in memory/history and returned by List
	// maxKeptUnaccepted bounds the remembered (and persisted) incoming offers from
	// untrusted devices that ended without being accepted (declined, cancelled or
	// timed out while pending); the oldest go first, so a flood of unsolicited
	// offers cannot push real history out.
	maxKeptUnaccepted = 20
	// maxItemSummaries is how many top-level items a Snapshot lists (Items); the
	// total is in Snapshot.ItemCount.
	maxItemSummaries = 50
	// maxPendingUntrustedEntries bounds the manifest entries of all undecided offers
	// from untrusted devices together; an offer beyond it is answered busy.
	maxPendingUntrustedEntries = 2 * protocol.MaxFiles
	// maxPendingUntrustedBytes bounds the manifests of all undecided offers from
	// untrusted devices together, measured with manifestCost; an offer beyond it is
	// answered busy (PrecheckOffer uses the offer's Content-Length instead, before it
	// is read).
	maxPendingUntrustedBytes = 64 << 20
	// manifestEntryCost is what manifestCost counts for one manifest entry besides
	// its path: about the memory a decoded protocol.FileEntry takes.
	manifestEntryCost = 48
	// precheckLogInterval is the least time between two log lines about offers
	// turned down before they were read.
	precheckLogInterval = 30 * time.Second
	// A DELETE for a transfer this device does not know yet is remembered for
	// earlyCancelTTL (at most maxEarlyCancels of them): the offer may still be on its
	// way, and is refused when it arrives.
	earlyCancelTTL     = time.Minute
	maxEarlyCancels    = 256
	freeSpaceMargin    = 64 << 20
	progressInterval   = 250 * time.Millisecond
	statusPollInterval = 250 * time.Millisecond
)

// Manager owns all transfers. Safe for concurrent use.
type Manager struct {
	opts   Options
	logf   func(format string, args ...any)
	selfID string

	// Timeouts and limits (fields so tests can shorten them).
	decisionTimeout    time.Duration
	verifyTimeout      time.Duration
	startTimeout       time.Duration
	supplyTimeout      time.Duration
	statusTimeout      time.Duration
	cancelTimeout      time.Duration
	offerTimeout       time.Duration
	decisionWait       time.Duration // sender: wait for the decision once the code shows (defaultDecisionWait)
	cancelGrace        time.Duration
	pendingEntryBudget int    // maxPendingUntrustedEntries
	pendingByteBudget  int64  // maxPendingUntrustedBytes
	holdAbandoned      bool   // keep the places of abandoned prompts (see abandoned); tests that flood turn it off
	recvChunkHook      func() // tests only: called after every chunk written while receiving
	// markOps, if set, replaces the system's quarantine marking of received items, on
	// every system (tests only).
	markOps *markOps
	// offerFn, if set, replaces Options.Client.Offer (tests only: injects transport
	// errors the real client produces on broken networks).
	offerFn func(ctx context.Context, addr, expectedID string, offer *protocol.Offer) (protocol.OfferResponse, error)

	baseCtx    context.Context // cancelled by Close
	baseCancel context.CancelFunc
	wg         sync.WaitGroup // transfer goroutines and in-flight uploads

	placeMu   sync.Mutex // serialises moving finished transfers into download folders
	partialMu sync.Mutex // serialises creating/removing the partial root
	histMu    sync.Mutex // serialises history writes; taken before mu, never inside it

	lastPrecheckLog atomic.Int64 // unix nanoseconds of the last log line of PrecheckOffer

	mu        sync.Mutex
	transfers map[string]*xfer
	// verifying holds the incoming offers that the user will decide on while they wait
	// for their sender's verification nonce (HandleSAS). They count against every
	// pending limit like prompts, and the sender can ask for their status and cancel
	// them, but nothing else sees them: they are not in transfers (no snapshot, event,
	// notification or history; Accept, Decline and Cancel don't find them). One whose
	// sender reveals a well-formed nonce moves to transfers as a prompt; every other
	// one ends unpublished.
	verifying map[string]*xfer
	// abandoned holds, for every prompt from an untrusted device that its sender took
	// back (cancelled or hung up) while it waited for the user, when it would have
	// timed out. Until then it still takes its place among the untrusted prompts
	// (roomLocked): taking prompts back doesn't make room for new ones any sooner, so
	// a device can't show the user prompts faster than maxPending per decision
	// timeout. Each prompt is a fresh one-in-a-million chance for a device that tries
	// to match the verification code another device shows.
	abandoned []time.Time
	closed    bool
	rev       uint64                    // revision of the latest event (Snapshot.Rev)
	early     map[earlyCancel]time.Time // DELETEs that came before their offer
	evQueue   []Event
	evRunning bool
	evIdle    chan struct{} // closed when the dispatcher goroutine exits
}

// The Manager is the peer server's handler; before an offer body is read it also
// tells the server which senders are trusted and which offers it would turn down
// anyway.
var (
	_ peer.Handler         = (*Manager)(nil)
	_ peer.TrustChecker    = (*Manager)(nil)
	_ peer.OfferPrechecker = (*Manager)(nil)
	_ peer.SASHandler      = (*Manager)(nil)
)

// NewManager creates a manager and loads history. It does not start network activity.
func NewManager(opts Options) *Manager {
	m := &Manager{
		opts:               opts,
		logf:               opts.Logf,
		decisionTimeout:    opts.DecisionTimeout,
		verifyTimeout:      defaultVerifyTimeout,
		startTimeout:       defaultStartTimeout,
		supplyTimeout:      defaultSupplyTimeout,
		statusTimeout:      defaultStatusTimeout,
		cancelTimeout:      defaultCancelTimeout,
		offerTimeout:       defaultOfferTimeout,
		decisionWait:       defaultDecisionWait,
		cancelGrace:        defaultCancelGrace,
		pendingEntryBudget: maxPendingUntrustedEntries,
		pendingByteBudget:  maxPendingUntrustedBytes,
		holdAbandoned:      true,
		transfers:          make(map[string]*xfer),
		verifying:          make(map[string]*xfer),
	}
	if m.logf == nil {
		m.logf = func(string, ...any) {}
	}
	if m.decisionTimeout <= 0 {
		m.decisionTimeout = defaultDecisionTimeout
	}
	if opts.Identity != nil {
		m.selfID = opts.Identity.ID
	} else if opts.Self != nil {
		m.selfID = opts.Self().ID
	}
	m.baseCtx, m.baseCancel = context.WithCancel(context.Background())
	m.loadHistory()
	m.cleanStalePartials()
	return m
}

// Info returns opts.Self().
func (m *Manager) Info() protocol.DeviceInfo { return m.self() }

// IsTrustedSender implements peer.TrustChecker: it reports whether senderID is a
// trusted device (Policy.IsTrusted), false without a policy. It is cheap and safe
// for concurrent use; the peer server calls it before it reads an offer body.
func (m *Manager) IsTrustedSender(senderID string) bool {
	p := m.opts.Policy
	return p != nil && p.IsTrusted(senderID)
}

// self returns this device's info with the authoritative ID and protocol version.
func (m *Manager) self() protocol.DeviceInfo {
	var info protocol.DeviceInfo
	if m.opts.Self != nil {
		info = m.opts.Self()
	}
	if m.selfID != "" {
		info.ID = m.selfID
	}
	info.Protocol = protocol.Version
	return info
}

// selfName is this device's display name for messages sent to peers. It calls the
// app's Self callback, so it must not be called while holding m.mu.
func (m *Manager) selfName() string {
	info := m.self()
	return displayName(info.Name, info.ID)
}

// Get returns a snapshot of one transfer.
func (m *Manager) Get(transferID string) (Snapshot, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	x, ok := m.transfers[transferID]
	if !ok {
		return Snapshot{}, false
	}
	return x.snapshotLocked(), true
}

// List returns snapshots of all known transfers, newest first (max 200).
func (m *Manager) List() []Snapshot {
	m.mu.Lock()
	xs := m.sortedLocked(func(*xfer) bool { return true })
	if len(xs) > maxKept {
		xs = xs[:maxKept]
	}
	out := make([]Snapshot, len(xs))
	for i, x := range xs {
		out[i] = x.snapshotLocked()
	}
	m.mu.Unlock()
	return out
}

// sortedLocked returns the transfers matching keep, newest first.
func (m *Manager) sortedLocked(keep func(*xfer) bool) []*xfer {
	xs := make([]*xfer, 0, len(m.transfers))
	for _, x := range m.transfers {
		if keep(x) {
			xs = append(xs, x)
		}
	}
	slices.SortFunc(xs, func(a, b *xfer) int {
		if c := b.createdAt.Compare(a.createdAt); c != 0 {
			return c
		}
		return strings.Compare(a.id, b.id)
	})
	return xs
}

// ClearFinished forgets all terminal transfers (and rewrites history).
func (m *Manager) ClearFinished() {
	m.mu.Lock()
	for id, x := range m.transfers {
		if x.state.Terminal() {
			delete(m.transfers, id)
		}
	}
	m.mu.Unlock()
	m.saveHistory()
}

// ActiveCount returns the number of non-terminal transfers that move bytes or wait on
// the network (preparing, waiting, transferring) — used for keep-awake.
func (m *Manager) ActiveCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, x := range m.transfers {
		switch x.state {
		case StatePreparing, StateWaiting, StateTransferring:
			n++
		}
	}
	return n
}

// PendingCount returns the number of incoming transfers waiting for a decision.
func (m *Manager) PendingCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, x := range m.transfers {
		if x.dir == Incoming && x.state == StatePending {
			n++
		}
	}
	return n
}

// Close cancels all non-terminal transfers, waits (≤ 3 s) for goroutines, and saves
// history.
func (m *Manager) Close() {
	deadline := time.Now().Add(closeWait)
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	for _, x := range m.verifying {
		if m.endVerifyLocked(x, protocol.StatusCancelled, "") {
			x.setPeerOutcomeSelf(protocol.StatusCancelled, reasonCancelledBy)
		}
	}
	for _, x := range m.transfers {
		if x.state.Terminal() || x.placing {
			continue
		}
		if x.dir == Incoming {
			x.setPeerOutcomeSelf(protocol.StatusCancelled, reasonCancelledBy)
		}
		m.transitionLocked(x, StateCancelled, "Interrupted")
	}
	m.mu.Unlock()
	m.baseCancel()

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Until(deadline)):
		m.logf("transfer: some transfers did not stop within %v", closeWait)
	}
	m.saveHistory()
	m.waitEvents(time.Until(deadline))
}
