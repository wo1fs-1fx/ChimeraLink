package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"chimeralink/internal/config"
	"chimeralink/internal/platform"
	"chimeralink/internal/protocol"
	"chimeralink/internal/transfer"
	"chimeralink/internal/tray"
)

// ---- a fake core: the local API of a headless core ----

type fakeCore struct {
	t     *testing.T
	token string

	srvMu sync.Mutex
	srv   *httptest.Server

	mu        sync.Mutex
	state     State
	streams   map[chan []byte]chan struct{} // event queue → kill
	clients   []string                      // "client" query of every stream
	calls     []string                      // "METHOD path body"
	connects  int
	launchErr bool     // POST /api/local/launch fails
	launched  []string // launch URLs handed out
}

func newFakeCore(t *testing.T) *fakeCore {
	f := &fakeCore{t: t, token: strings.Repeat("cd", 32), streams: map[chan []byte]chan struct{}{}}
	f.state = State{
		Self: SelfView{Name: "ubuntu"},
		Settings: SettingsView{
			DeviceName: "ubuntu", DownloadDir: t.TempDir(), ReceiveMode: protocol.ReceiveEveryone,
			CopyTextToClipboard: true, OpenWindowOnRequest: true, Notifications: true,
			TrustedDevices: []config.TrustedDevice{}, ManualPeers: []string{},
		},
		Peers: []PeerView{}, Transfers: []transfer.Snapshot{},
		Env: Env{Shell: "headless", Version: "9.9.9", OS: protocol.PlatformLinux},
	}
	f.start()
	t.Cleanup(f.stop)
	return f
}

func (f *fakeCore) start() {
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	f.srvMu.Lock()
	f.srv = srv
	f.srvMu.Unlock()
}

func (f *fakeCore) server() *httptest.Server {
	f.srvMu.Lock()
	defer f.srvMu.Unlock()
	return f.srv
}

func (f *fakeCore) port() int { return f.server().Listener.Addr().(*net.TCPAddr).Port }

// update changes the state that the next "hello" reports.
func (f *fakeCore) update(fn func(*State)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(&f.state)
}

// settings returns the current settings.
func (f *fakeCore) settings() SettingsView {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state.Settings
}

func (f *fakeCore) client() *LocalClient { return NewLocalClient(f.port(), f.token) }

// stop ends every stream and the server ("the core quit").
func (f *fakeCore) stop() {
	f.dropStreams()
	srv := f.server()
	srv.CloseClientConnections()
	srv.Close()
}

// restart stops the core and starts it again on a new port.
func (f *fakeCore) restart() {
	f.stop()
	f.start()
}

func (f *fakeCore) dropStreams() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for ch, kill := range f.streams {
		close(kill)
		delete(f.streams, ch)
	}
}

func (f *fakeCore) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(tokenHeader) != f.token {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.calls = append(f.calls, strings.TrimSpace(r.Method+" "+r.URL.Path+" "+string(body)))
	f.mu.Unlock()
	switch {
	case r.Method == "GET" && r.URL.Path == "/api/local/events":
		f.serveEvents(w, r)
	case r.Method == "GET" && r.URL.Path == "/api/local/ping":
		writeJSON(w, 200, PingResponse{OK: true, PID: 4242, Version: "9.9.9"})
	case r.Method == "PATCH" && r.URL.Path == "/api/local/settings":
		var p SettingsPatch
		if err := json.Unmarshal(body, &p); err != nil {
			writeError(w, 400, err.Error())
			return
		}
		f.mu.Lock()
		if p.ReceiveMode != nil {
			f.state.Settings.ReceiveMode = *p.ReceiveMode
		}
		s := f.state.Settings
		f.mu.Unlock()
		f.push("settings", s)
		writeJSON(w, 200, s)
	case r.Method == "POST" && r.URL.Path == "/api/local/stage":
		writeJSON(w, 200, StagedView{Items: []protocol.ItemSummary{}, Paths: []string{}})
	case r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/api/local/transfers/"):
		writeJSON(w, 200, empty)
	case r.Method == "POST" && r.URL.Path == "/api/local/quit":
		writeJSON(w, 200, empty)
	case r.Method == "POST" && r.URL.Path == "/api/local/launch":
		var l launchCodes
		u := f.server().URL + launchFragment + l.issue()
		f.mu.Lock()
		fail := f.launchErr
		if !fail {
			f.launched = append(f.launched, u)
		}
		f.mu.Unlock()
		if fail {
			writeError(w, 503, "ChimeraLink is shutting down")
			return
		}
		writeJSON(w, 200, launchResponse{URL: u})
	default:
		writeError(w, 404, "not found")
	}
}

func (f *fakeCore) serveEvents(w http.ResponseWriter, r *http.Request) {
	ch, kill := make(chan []byte, 64), make(chan struct{})
	f.mu.Lock()
	f.streams[ch] = kill
	f.clients = append(f.clients, r.URL.Query().Get("client"))
	f.connects++
	hello, _ := json.Marshal(f.state)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(200)
	_, _ = w.Write(frame("hello", hello))
	w.(http.Flusher).Flush()
	for {
		select {
		case b := <-ch:
			_, _ = w.Write(b)
			w.(http.Flusher).Flush()
		case <-kill:
			return
		case <-r.Context().Done():
			return
		}
	}
}

// push sends an event to every connected stream.
func (f *fakeCore) push(name string, v any) {
	data, _ := json.Marshal(v)
	f.mu.Lock()
	defer f.mu.Unlock()
	for ch := range f.streams {
		ch <- frame(name, data)
	}
}

func (f *fakeCore) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeCore) called(prefix string) bool {
	return slices.ContainsFunc(f.recorded(), func(c string) bool { return strings.HasPrefix(c, prefix) })
}

func (f *fakeCore) connections() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connects
}

// ---- fake desktop (notifications, window, clipboard, tray) ----

type askReply struct {
	key string
	err error
}

type fakeDesktop struct {
	mu        sync.Mutex
	notes     []platform.Notification
	asked     []platform.Notification
	actions   [][]platform.Action
	replies   chan askReply // answers for NotifyWithActions (it blocks until one or ctx ends)
	withdrawn int           // NotifyWithActions calls ended by their context
	windows   []string
	paths     []string
	clips     []string
	pick      []string
	pickErr   error
	tray      *fakeTray
}

func newFakeDesktop() *fakeDesktop {
	return &fakeDesktop{replies: make(chan askReply, 8), tray: newFakeTray()}
}

func (d *fakeDesktop) sys() *companionSys {
	lock := func(fn func()) { d.mu.Lock(); defer d.mu.Unlock(); fn() }
	return &companionSys{
		notify: func(n platform.Notification) error { lock(func() { d.notes = append(d.notes, n) }); return nil },
		notifyWithActions: func(ctx context.Context, n platform.Notification, acts []platform.Action) (string, error) {
			lock(func() { d.asked = append(d.asked, n); d.actions = append(d.actions, acts) })
			select {
			case r := <-d.replies:
				return r.key, r.err
			case <-ctx.Done():
				lock(func() { d.withdrawn++ })
				return "", ctx.Err()
			}
		},
		openWindow:      func(u string) error { lock(func() { d.windows = append(d.windows, u) }); return nil },
		openPath:        func(p string) error { lock(func() { d.paths = append(d.paths, p) }); return nil },
		copyToClipboard: func(s string) error { lock(func() { d.clips = append(d.clips, s) }); return nil },
		pickFiles:       func() (p []string, err error) { lock(func() { p, err = d.pick, d.pickErr }); return },
		tray:            d.tray,
	}
}

func (d *fakeDesktop) get() (notes, asked []platform.Notification, windows, paths, clips []string, withdrawn int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.notes), slices.Clone(d.asked), slices.Clone(d.windows), slices.Clone(d.paths), slices.Clone(d.clips), d.withdrawn
}

type fakeTray struct {
	mu       sync.Mutex
	cb       tray.Callbacks
	started  chan struct{}
	quit     chan struct{}
	once     sync.Once
	modes    []protocol.ReceiveMode
	busy     []bool
	statuses []string
}

func newFakeTray() *fakeTray {
	return &fakeTray{started: make(chan struct{}), quit: make(chan struct{})}
}

func (f *fakeTray) Run(cb tray.Callbacks, mode protocol.ReceiveMode) {
	f.mu.Lock()
	f.cb = cb
	f.modes = append(f.modes, mode)
	f.mu.Unlock()
	close(f.started)
	<-f.quit
}

func (f *fakeTray) SetReceiveMode(m protocol.ReceiveMode) {
	f.mu.Lock()
	f.modes = append(f.modes, m)
	f.mu.Unlock()
}

func (f *fakeTray) SetBusy(b bool) { f.mu.Lock(); f.busy = append(f.busy, b); f.mu.Unlock() }

func (f *fakeTray) SetStatus(s string) {
	f.mu.Lock()
	f.statuses = append(f.statuses, s)
	f.mu.Unlock()
}

func (f *fakeTray) Quit() { f.once.Do(func() { close(f.quit) }) }

func (f *fakeTray) status() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.statuses) == 0 {
		return ""
	}
	return f.statuses[len(f.statuses)-1]
}

func (f *fakeTray) callbacks() tray.Callbacks {
	<-f.started
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cb
}

// ---- running a companion ----

type companionRun struct {
	core *fakeCore
	desk *fakeDesktop
	c    *companion
	done chan error
	find func() int // number of Find calls
}

// startCompanion runs a companion against core until the test ends.
func startCompanion(t *testing.T, core *fakeCore, background bool) *companionRun {
	t.Helper()
	desk := newFakeDesktop()
	var findMu sync.Mutex
	finds := 0
	c := newCompanion(CompanionOptions{
		Client: core.client(),
		Find: func(ctx context.Context) (*LocalClient, error) {
			findMu.Lock()
			finds++
			findMu.Unlock()
			cl := core.client()
			pctx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			if _, err := cl.Ping(pctx); err != nil {
				return nil, ErrNotRunning
			}
			return cl, nil
		},
		Background: background,
		Logf:       t.Logf,
		sys:        desk.sys(),
	})
	r := &companionRun{core: core, desk: desk, c: c, done: make(chan error, 1), find: func() int {
		findMu.Lock()
		defer findMu.Unlock()
		return finds
	}}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { r.done <- c.run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-r.done:
		case <-time.After(10 * time.Second):
			t.Error("the companion did not stop")
		}
	})
	eventually(t, "companion connected", func() bool { return core.connections() >= 1 && strings.Contains(desk.tray.status(), "receiving") })
	return r
}

func pendingRequest(id string) transfer.Snapshot {
	return transfer.Snapshot{
		ID: id, Direction: transfer.Incoming, Kind: protocol.KindFiles, State: transfer.StatePending,
		Peer: transfer.PeerRef{Name: "Morgan's MacBook"}, Items: []protocol.ItemSummary{{Name: "report.pdf", Files: 1}},
	}
}

func notifyRequest(id string) shellNotify {
	return shellNotify{Type: "notify", Title: "ChimeraLink", Body: "Morgan's MacBook wants to send you report.pdf", TransferID: id, Category: "request"}
}

// ---- tests ----

func TestCompanionConnectsAsDesktopClient(t *testing.T) {
	core := newFakeCore(t)
	r := startCompanion(t, core, true)
	core.mu.Lock()
	clients := slices.Clone(core.clients)
	core.mu.Unlock()
	if !slices.Equal(clients, []string{"desktop"}) {
		t.Fatalf("event streams opened with client = %q", clients)
	}
	if got := r.desk.tray.status(); got != "ChimeraLink — receiving from everyone"+companionServiceNote {
		t.Fatalf("tooltip = %q", got)
	}
	if _, _, w, _, _, _ := r.desk.get(); len(w) != 0 {
		t.Fatalf("--background must not open the window: %v", w)
	}
}

func TestCompanionOpensWindowAtStart(t *testing.T) {
	core := newFakeCore(t)
	r := startCompanion(t, core, false)
	eventually(t, "window", func() bool { _, _, w, _, _, _ := r.desk.get(); return len(w) == 1 })
	// A single-use launch URL from the core, never the token (the browser's command
	// line is readable by every local user).
	core.mu.Lock()
	launched := slices.Clone(core.launched)
	core.mu.Unlock()
	_, _, w, _, _, _ := r.desk.get()
	if len(launched) != 1 || w[0] != launched[0] || !strings.HasPrefix(w[0], core.server().URL+"/#code=") {
		t.Fatalf("window URL = %q, launch URLs %q", w[0], launched)
	}
	if strings.Contains(w[0], core.token) || strings.Contains(w[0], "token") {
		t.Fatalf("the window URL carries the token: %q", w[0])
	}
}

func TestCompanionRequestAccept(t *testing.T) {
	core := newFakeCore(t)
	r := startCompanion(t, core, true)
	id := strings.Repeat("a1", 16)
	core.push("transfer", pendingRequest(id))
	core.push("notify", notifyRequest(id))
	eventually(t, "request notification", func() bool { _, asked, _, _, _, _ := r.desk.get(); return len(asked) == 1 })
	_, asked, _, _, _, _ := r.desk.get()
	if asked[0].Body != "Morgan's MacBook wants to send you report.pdf" || asked[0].Title != "ChimeraLink" {
		t.Fatalf("asked = %+v", asked[0])
	}
	r.desk.mu.Lock()
	acts := r.desk.actions[0]
	r.desk.mu.Unlock()
	if !slices.Equal(acts, []platform.Action{{Key: "accept", Label: "Accept"}, {Key: "decline", Label: "Decline"}, {Key: "default"}}) {
		t.Fatalf("actions = %+v", acts)
	}
	r.desk.replies <- askReply{key: "accept"}
	eventually(t, "accept call", func() bool {
		return core.called("POST /api/local/transfers/" + id + `/accept {"trust":false}`)
	})
	if core.called("POST /api/local/transfers/" + id + "/decline") {
		t.Fatal("declined as well")
	}
}

func TestCompanionRequestDecline(t *testing.T) {
	core := newFakeCore(t)
	r := startCompanion(t, core, true)
	id := strings.Repeat("b2", 16)
	core.push("notify", notifyRequest(id))
	eventually(t, "request notification", func() bool { _, asked, _, _, _, _ := r.desk.get(); return len(asked) == 1 })
	r.desk.replies <- askReply{key: "decline"}
	eventually(t, "decline call", func() bool { return core.called("POST /api/local/transfers/" + id + "/decline") })
	if core.called("POST /api/local/transfers/" + id + "/accept") {
		t.Fatal("accepted as well")
	}
}

func TestCompanionRequestBodyClickOpensWindow(t *testing.T) {
	core := newFakeCore(t)
	r := startCompanion(t, core, true)
	core.push("notify", notifyRequest(strings.Repeat("c3", 16)))
	eventually(t, "request notification", func() bool { _, asked, _, _, _, _ := r.desk.get(); return len(asked) == 1 })
	r.desk.replies <- askReply{key: "default"}
	eventually(t, "window", func() bool { _, _, w, _, _, _ := r.desk.get(); return len(w) == 1 })
	if core.called("POST /api/local/transfers/") {
		t.Fatalf("a body click must not decide: %v", core.recorded())
	}
}

func TestCompanionRequestWithoutButtons(t *testing.T) {
	core := newFakeCore(t)
	r := startCompanion(t, core, true)
	core.push("notify", notifyRequest(strings.Repeat("d4", 16)))
	eventually(t, "request notification", func() bool { _, asked, _, _, _, _ := r.desk.get(); return len(asked) == 1 })
	// notify-send without action support: the platform showed a plain notification.
	r.desk.replies <- askReply{err: fmt.Errorf("no buttons: %w", platform.ErrUnsupported)}
	eventually(t, "window (open_window_on_request)", func() bool { _, _, w, _, _, _ := r.desk.get(); return len(w) == 1 })
	// The core's "show" for the same request is merged with that open.
	core.push("show", shellSimple{Type: "show"})
	time.Sleep(100 * time.Millisecond)
	if _, _, w, _, _, _ := r.desk.get(); len(w) != 1 {
		t.Fatalf("windows = %v", w)
	}
}

func TestCompanionWithdrawsRequestDecidedElsewhere(t *testing.T) {
	core := newFakeCore(t)
	r := startCompanion(t, core, true)
	id := strings.Repeat("e5", 16)
	core.push("transfer", pendingRequest(id))
	core.push("notify", notifyRequest(id))
	eventually(t, "request notification", func() bool { _, asked, _, _, _, _ := r.desk.get(); return len(asked) == 1 })
	accepted := pendingRequest(id)
	accepted.State = transfer.StateTransferring
	core.push("transfer", accepted) // accepted in the window
	eventually(t, "notification withdrawn", func() bool { _, _, _, _, _, n := r.desk.get(); return n == 1 })
	if core.called("POST /api/local/transfers/") {
		t.Fatal("no decision expected from the companion")
	}
}

func TestCompanionOtherNotifications(t *testing.T) {
	core := newFakeCore(t)
	r := startCompanion(t, core, true)
	id := strings.Repeat("f6", 16)
	core.push("notify", shellNotify{Type: "notify", Title: "ChimeraLink", Body: "Received report.pdf from Mac", TransferID: id, Category: "received"})
	core.push("notify", shellNotify{Type: "notify", Title: "Couldn't receive from Mac", Body: "Interrupted", TransferID: id, Category: "failed"})
	eventually(t, "notifications", func() bool { n, _, _, _, _, _ := r.desk.get(); return len(n) == 2 })
	notes, asked, _, _, _, _ := r.desk.get()
	if len(asked) != 0 {
		t.Fatalf("only requests get buttons: %+v", asked)
	}
	slices.SortFunc(notes, func(a, b platform.Notification) int { return strings.Compare(a.Title, b.Title) })
	if notes[0].URL != "chimeralink://reveal/"+id || notes[0].Body != "Received report.pdf from Mac" || notes[1].URL != "chimeralink://open" {
		t.Fatalf("notes = %+v", notes)
	}
	// Notifications turned off in the settings: nothing is shown.
	s := core.settings()
	s.Notifications = false
	core.push("settings", s)
	core.push("notify", notifyRequest(id))
	core.push("notify", shellNotify{Type: "notify", Title: "x", Body: "y", Category: "text"})
	time.Sleep(150 * time.Millisecond)
	if n, a, _, _, _, _ := r.desk.get(); len(n) != 2 || len(a) != 0 {
		t.Fatalf("shown although disabled: %+v %+v", n, a)
	}
}

func TestCompanionCopiesReceivedText(t *testing.T) {
	core := newFakeCore(t)
	// An old text in the history is not copied again on connect.
	old := transfer.Snapshot{ID: strings.Repeat("01", 16), Direction: transfer.Incoming, Kind: protocol.KindText, State: transfer.StateDone, Text: "old text", Items: []protocol.ItemSummary{}}
	core.update(func(st *State) { st.Transfers = []transfer.Snapshot{old} })
	r := startCompanion(t, core, true)
	id := strings.Repeat("02", 16)
	text := transfer.Snapshot{ID: id, Direction: transfer.Incoming, Kind: protocol.KindText, State: transfer.StatePending, Items: []protocol.ItemSummary{}}
	core.push("transfer", text)
	text.State, text.Text = transfer.StateDone, "https://example.com/from-the-mac"
	core.push("transfer", text)
	core.push("transfer", text) // repeated event: copied once
	sent := text
	sent.ID, sent.Direction = strings.Repeat("03", 16), transfer.Outgoing
	core.push("transfer", sent) // our own outgoing text: not copied
	eventually(t, "clipboard", func() bool { _, _, _, _, c, _ := r.desk.get(); return len(c) == 1 })
	time.Sleep(100 * time.Millisecond)
	if _, _, _, _, c, _ := r.desk.get(); !slices.Equal(c, []string{"https://example.com/from-the-mac"}) {
		t.Fatalf("clipboard = %q", c)
	}
	// copy_text_to_clipboard off: not copied.
	s := core.settings()
	s.CopyTextToClipboard = false
	core.push("settings", s)
	text.ID = strings.Repeat("04", 16)
	core.push("transfer", text)
	time.Sleep(100 * time.Millisecond)
	if _, _, _, _, c, _ := r.desk.get(); len(c) != 1 {
		t.Fatalf("copied although disabled: %q", c)
	}
}

func TestCompanionBadgeAndBusyTooltip(t *testing.T) {
	core := newFakeCore(t)
	r := startCompanion(t, core, true)
	core.push("badge", shellBadge{Type: "badge", Count: 2})
	eventually(t, "badge tooltip", func() bool { return r.desk.tray.status() == "ChimeraLink — 2 requests waiting"+companionServiceNote })
	core.push("badge", shellBadge{Type: "badge", Count: 1})
	eventually(t, "one request", func() bool { return r.desk.tray.status() == "ChimeraLink — 1 request waiting"+companionServiceNote })
	core.push("badge", shellBadge{Type: "badge", Count: 0})
	out := transfer.Snapshot{ID: strings.Repeat("05", 16), Direction: transfer.Outgoing, Kind: protocol.KindFiles, State: transfer.StateTransferring, Items: []protocol.ItemSummary{}}
	core.push("transfer", out)
	eventually(t, "busy tooltip", func() bool { return r.desk.tray.status() == "ChimeraLink — transferring…"+companionServiceNote })
	r.desk.tray.mu.Lock()
	busy := slices.Clone(r.desk.tray.busy)
	r.desk.tray.mu.Unlock()
	if len(busy) == 0 || !busy[len(busy)-1] {
		t.Fatalf("tray busy = %v", busy)
	}
	out.State = transfer.StateDone
	core.push("transfer", out)
	eventually(t, "idle tooltip", func() bool {
		return r.desk.tray.status() == "ChimeraLink — receiving from everyone"+companionServiceNote
	})
}

func TestCompanionReconnectsAfterCoreRestart(t *testing.T) {
	core := newFakeCore(t)
	r := startCompanion(t, core, true)
	oldPort, connects := core.port(), core.connections()
	core.stop()
	eventually(t, "not connected tooltip", func() bool { return r.desk.tray.status() == "ChimeraLink — not connected" })
	findsBefore := r.find()
	time.Sleep(1500 * time.Millisecond)
	if n := r.find() - findsBefore; n > 6 {
		t.Fatalf("%d reconnect attempts in 1.5 s: the companion spins", n)
	}
	core.start() // back, on another port (Find reads it again)
	if core.port() == oldPort {
		t.Log("the restarted fake core got the same port")
	}
	eventually(t, "reconnected", func() bool {
		return core.connections() > connects && strings.Contains(r.desk.tray.status(), "receiving from everyone")
	})
	// The new connection works: events arrive and actions reach the new core.
	core.push("badge", shellBadge{Type: "badge", Count: 3})
	eventually(t, "badge after reconnect", func() bool { return strings.Contains(r.desk.tray.status(), "3 requests waiting") })
	cb := r.desk.tray.callbacks()
	cb.OnReceiveMode(protocol.ReceiveTrusted)
	eventually(t, "patch on the new core", func() bool { return core.called(`PATCH /api/local/settings {"receive_mode":"trusted"}`) })
}

func TestCompanionTrayActions(t *testing.T) {
	core := newFakeCore(t)
	r := startCompanion(t, core, true)
	cb := r.desk.tray.callbacks()

	cb.OnReceiveMode(protocol.ReceiveOff)
	eventually(t, "receive mode patched", func() bool { return core.called(`PATCH /api/local/settings {"receive_mode":"off"}`) })
	eventually(t, "tray follows the settings event", func() bool {
		r.desk.tray.mu.Lock()
		defer r.desk.tray.mu.Unlock()
		return r.desk.tray.modes[len(r.desk.tray.modes)-1] == protocol.ReceiveOff
	})

	cb.OnOpenDownloads()
	eventually(t, "downloads opened", func() bool { _, _, _, p, _, _ := r.desk.get(); return len(p) == 1 })
	if _, _, _, p, _, _ := r.desk.get(); p[0] != core.settings().DownloadDir {
		t.Fatalf("opened %v", p)
	}

	r.desk.mu.Lock()
	r.desk.pick = []string{"/home/u/a.txt", "/home/u/Photos"}
	r.desk.mu.Unlock()
	cb.OnSendFiles()
	eventually(t, "staged", func() bool { return core.called(`POST /api/local/stage {"paths":["/home/u/a.txt","/home/u/Photos"]}`) })
	eventually(t, "window after staging", func() bool { _, _, w, _, _, _ := r.desk.get(); return len(w) == 1 })

	r.desk.mu.Lock()
	r.desk.pick, r.desk.pickErr = nil, platform.ErrUnsupported
	r.desk.mu.Unlock()
	cb.OnSendFiles() // no native picker: the window's chooser
	eventually(t, "window without a picker", func() bool { _, _, w, _, _, _ := r.desk.get(); return len(w) == 2 })

	cb.OnOpen() // menu clicks always open
	eventually(t, "window from the menu", func() bool { _, _, w, _, _, _ := r.desk.get(); return len(w) == 3 })
}

func TestCompanionQuitLeavesCoreRunning(t *testing.T) {
	core := newFakeCore(t)
	r := startCompanion(t, core, true)
	r.desk.tray.callbacks().OnQuit()
	select {
	case err := <-r.done:
		if err != nil {
			t.Fatal(err)
		}
		r.done <- nil // for the cleanup
	case <-time.After(5 * time.Second):
		t.Fatal("Quit did not stop the companion")
	}
	if core.called("POST /api/local/quit") {
		t.Fatal("quitting the companion must not quit the core")
	}
	if _, err := core.client().Ping(t.Context()); err != nil {
		t.Fatalf("core: %v", err)
	}
}

func TestCompanionLeavesCoreWithOwnIcon(t *testing.T) {
	core := newFakeCore(t)
	core.update(func(st *State) { st.Env.Shell = "browser" })
	desk := newFakeDesktop()
	c := newCompanion(CompanionOptions{Client: core.client(), Background: true, Logf: t.Logf, sys: desk.sys()})
	done := make(chan error, 1)
	go func() { done <- c.run(context.Background()) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the companion stayed next to a core that has its own tray")
	}
}

func TestCompanionTooltipText(t *testing.T) {
	for _, tc := range []struct {
		connected bool
		pending   int
		busy      bool
		mode      protocol.ReceiveMode
		want      string
	}{
		{false, 3, true, protocol.ReceiveOff, "ChimeraLink — not connected"},
		{true, 0, false, protocol.ReceiveTrusted, "ChimeraLink — receiving from trusted devices only" + companionServiceNote},
		{true, 0, false, protocol.ReceiveOff, "ChimeraLink — receiving off" + companionServiceNote},
		{true, 0, true, protocol.ReceiveOff, "ChimeraLink — transferring…" + companionServiceNote},
		{true, 1, true, protocol.ReceiveOff, "ChimeraLink — 1 request waiting" + companionServiceNote},
	} {
		if got := companionTooltip(tc.connected, tc.pending, tc.busy, tc.mode); got != tc.want {
			t.Errorf("companionTooltip(%v, %d, %v, %s) = %q, want %q", tc.connected, tc.pending, tc.busy, tc.mode, got, tc.want)
		}
	}
}
