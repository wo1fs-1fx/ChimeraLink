package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"
)

// SSE tuning.
const (
	sseClientBuffer = 256              // queued events per client before it is dropped
	sseWriteTimeout = 10 * time.Second // a client that cannot take a write in time is dropped
	ssePingInterval = 15 * time.Second
	sseRetryMillis  = "2000"
)

// sseEvent is one encoded event.
type sseEvent struct {
	name string
	data []byte
}

// clientKind tells subscribers apart (SPEC §8.2).
type clientKind uint8

const (
	clientWindow   clientKind = iota // a UI window (the web UI's EventSource)
	clientDesktop                    // a desktop companion (events?client=desktop)
	clientInternal                   // an in-process subscriber (App.Events)
	clientCLI                        // a command-line watcher (events?client=cli), e.g. "chimeralink send --to"
)

// Values of the "client" query parameter of GET /api/local/events: desktopClientParam
// marks a desktop companion's stream, cliClientParam a command-line watcher's. Neither
// counts as a UI window.
const (
	desktopClientParam = "desktop"
	cliClientParam     = "cli"
)

// sseClient is one subscriber. done is closed when the hub drops it (slow consumer
// or shutdown).
type sseClient struct {
	ch   chan sseEvent
	done chan struct{}
	once sync.Once
	kind clientKind
}

func (c *sseClient) drop() { c.once.Do(func() { close(c.done) }) }

// hub fans events out to subscribers without ever blocking the publisher: a client
// whose buffer is full is disconnected (an EventSource reconnects and re-syncs from
// "hello").
type hub struct {
	mu          sync.Mutex
	clients     map[*sseClient]struct{}
	closed      bool
	lastConnect time.Time // last UI window connection
}

func newHub() *hub { return &hub{clients: make(map[*sseClient]struct{})} }

// subscribe registers an in-process subscriber (internal) or a UI window.
func (h *hub) subscribe(internal bool) *sseClient {
	if internal {
		return h.subscribeKind(clientInternal)
	}
	return h.subscribeKind(clientWindow)
}

// subscribeKind registers a client. After close the returned client is already done.
func (h *hub) subscribeKind(kind clientKind) *sseClient {
	c := &sseClient{ch: make(chan sseEvent, sseClientBuffer), done: make(chan struct{}), kind: kind}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		c.drop()
		return c
	}
	h.clients[c] = struct{}{}
	if kind == clientWindow {
		h.lastConnect = time.Now()
	}
	return c
}

func (h *hub) unsubscribe(c *sseClient) {
	h.mu.Lock()
	delete(h.clients, c)
	h.mu.Unlock()
	c.drop()
}

// publish encodes v once and queues it for every client.
func (h *hub) publish(name string, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	ev := sseEvent{name: name, data: data}
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.clients {
		select {
		case c.ch <- ev:
		default:
			delete(h.clients, c)
			c.drop()
		}
	}
}

// clientCount returns the number of connected UI windows.
func (h *hub) clientCount() int { return h.count(clientWindow) }

// desktopCount returns the number of connected desktop companions.
func (h *hub) desktopCount() int { return h.count(clientDesktop) }

func (h *hub) count(kind clientKind) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for c := range h.clients {
		if c.kind == kind {
			n++
		}
	}
	return n
}

// lastConnectTime returns when a UI window last connected (zero if never).
func (h *hub) lastConnectTime() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lastConnect
}

// close disconnects every client and refuses new ones.
func (h *hub) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	for c := range h.clients {
		c.drop()
	}
	clear(h.clients)
}

// handleEvents serves GET /api/local/events: "hello" with the full state first, then
// live events, with a ": ping" comment every 15 s. A stream opened with
// ?client=desktop belongs to a desktop companion, one opened with ?client=cli to a
// command-line watcher, any other to a UI window. Only UI windows count for
// clientCount and lastConnectTime (they decide whether show() opens a window).
func (a *App) handleEvents(w http.ResponseWriter, r *http.Request) {
	kind := clientWindow
	switch r.URL.Query().Get("client") {
	case desktopClientParam:
		kind = clientDesktop
	case cliClientParam:
		kind = clientCLI
	}
	c := a.hub.subscribeKind(kind)
	defer a.hub.unsubscribe(c)

	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	write := func(chunks ...[]byte) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
		for _, b := range chunks {
			if _, err := w.Write(b); err != nil {
				return false
			}
		}
		return rc.Flush() == nil
	}

	hello, err := json.Marshal(a.State())
	if err != nil {
		a.logf("encoding state: %v", err)
		return
	}
	if !write([]byte("retry: "+sseRetryMillis+"\n\n"), frame("hello", hello)) {
		return
	}
	ping := time.NewTicker(a.pingInterval())
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-c.done:
			return
		case ev := <-c.ch:
			if !write(frame(ev.name, ev.data)) {
				return
			}
		case <-ping.C:
			if !write([]byte(": ping\n\n")) {
				return
			}
		}
	}
}

// pingInterval is the SSE heartbeat period (shortened by tests via ssePingOverride).
func (a *App) pingInterval() time.Duration {
	if d := ssePingOverride; d > 0 {
		return d
	}
	return ssePingInterval
}

// ssePingOverride lets tests use a short heartbeat.
var ssePingOverride time.Duration

// frame formats one SSE event. JSON never contains raw newlines, so one data line
// suffices.
func frame(name string, data []byte) []byte {
	b := make([]byte, 0, len(name)+len(data)+16)
	b = append(b, "event: "...)
	b = append(b, name...)
	b = append(b, "\ndata: "...)
	b = append(b, data...)
	return append(b, "\n\n"...)
}

// errStreamClosed is returned by Events when the app shuts down.
var errStreamClosed = errors.New("ChimeraLink stopped")

// Events delivers the same stream as GET /api/local/events in-process: "hello" with
// the full state, then every event, until ctx is done, fn returns an error (which is
// returned) or the app shuts down. fn must not block for long; data is only valid
// during the call.
func (a *App) Events(ctx context.Context, fn func(name string, data []byte) error) error {
	c := a.hub.subscribe(true)
	defer a.hub.unsubscribe(c)
	hello, err := json.Marshal(a.State())
	if err != nil {
		return err
	}
	if err := fn("hello", hello); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.done:
			return errStreamClosed
		case ev := <-c.ch:
			if err := fn(ev.name, ev.data); err != nil {
				return err
			}
		}
	}
}

// ---- state synchronisation ----

// dirtyFlags mark parts of the state whose SSE event must be re-sent.
type dirtyFlags uint32

const (
	dirtySelf dirtyFlags = 1 << iota
	dirtySettings
	dirtyPeers
	dirtyEnv
)

// markDirty schedules fresh "self"/"settings"/"peers"/"env" events. The sync loop
// reads the current state when it sends, so the last event always reflects the
// latest state no matter how changes interleave.
func (a *App) markDirty(f dirtyFlags) {
	a.dirtyMu.Lock()
	a.dirtyBits |= f
	a.dirtyMu.Unlock()
	select {
	case a.dirtySig <- struct{}{}:
	default:
	}
}

// startLoops starts the event and sync loops.
func (a *App) startLoops() {
	a.loops.Go(a.syncLoop)
	a.loops.Go(a.eventLoop)
}

func (a *App) syncLoop() {
	for {
		select {
		case <-a.loopStop:
			return
		case <-a.dirtySig:
			a.dirtyMu.Lock()
			f := a.dirtyBits
			a.dirtyBits = 0
			a.dirtyMu.Unlock()
			a.flushDirty(f)
		}
	}
}

func (a *App) flushDirty(f dirtyFlags) {
	if f&dirtySelf != 0 {
		a.hub.publish("self", a.selfView())
	}
	if f&dirtySettings != 0 {
		a.hub.publish("settings", newSettingsView(a.store.Get()))
	}
	if f&dirtyPeers != 0 {
		peers := a.onlinePeers()
		a.followTrustedRenames(peers) // a rename sends a "settings" event of its own
		a.hub.publish("peers", a.peerViewsOf(peers))
	}
	if f&dirtyEnv != 0 {
		a.hub.publish("env", a.env())
	}
}
