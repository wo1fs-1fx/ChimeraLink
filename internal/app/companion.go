package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sync"
	"time"
	"unicode/utf8"

	"chimeralink/internal/platform"
	"chimeralink/internal/protocol"
	"chimeralink/internal/transfer"
	"chimeralink/internal/tray"
	"chimeralink/internal/version"
)

// The desktop companion (SPEC §8.1) is what plain "chimeralink" runs on Linux inside a
// graphical session while a separate headless core — normally the systemd user
// service — owns the config directory. It shows the tray icon, turns the core's
// desktop events (SPEC §8.2) into notifications (Accept/Decline buttons for
// requests), opens the app window, copies received text to the clipboard and talks
// to the core only through its local API. Quitting it leaves the core running.

// Companion timing.
const (
	companionMinBackoff = 250 * time.Millisecond // first reconnect delay
	companionMaxBackoff = 5 * time.Second        // reconnect delay cap
	// companionOpenDebounce merges automatic window opens ("show" events, request
	// fallbacks) that come closer together than this; menu clicks always open.
	companionOpenDebounce = 3 * time.Second
	// companionStartWait is how long "Open ChimeraLink" waits for a core it (re)started.
	companionStartWait   = 10 * time.Second
	companionCallTimeout = 15 * time.Second
	companionStopWait    = 5 * time.Second
)

// companionServiceNote ends the tooltip while attached: quitting the companion does
// not stop the core.
const companionServiceNote = " (background service: keeps receiving after Quit)"

// requestActions are the buttons of an incoming-request notification. "default"
// (no label) is a click on the notification body.
var requestActions = []platform.Action{
	{Key: "accept", Label: "Accept"},
	{Key: "decline", Label: "Decline"},
	{Key: "default"},
}

// errCompanionDone ends the event stream when the companion quits on its own.
var errCompanionDone = errors.New("companion closed")

// CompanionOptions configures RunCompanion.
type CompanionOptions struct {
	// Client talks to the running core (see FindRunning). Required.
	Client *LocalClient
	// Find locates the core again after the connection was lost (it may come back on
	// another port). Nil keeps using Client.
	Find func(ctx context.Context) (*LocalClient, error)
	// Background starts without opening the window (login item, --background).
	Background bool
	// StartCore, if set, is called when the user asks for the window while the core
	// is unreachable (e.g. to start the stopped background service).
	StartCore func() error
	// Logf receives log lines; nil discards them.
	Logf func(format string, args ...any)

	sys *companionSys // OS integration override (tests)
}

// companionSys is the OS integration of the companion.
type companionSys struct {
	notify            func(platform.Notification) error
	notifyWithActions func(ctx context.Context, n platform.Notification, actions []platform.Action) (string, error)
	openWindow        func(url string) error
	openPath          func(path string) error
	copyToClipboard   func(text string) error
	pickFiles         func() ([]string, error)
	tray              companionTray
}

func defaultCompanionSys() *companionSys {
	return &companionSys{
		notify:            platform.Notify,
		notifyWithActions: platform.NotifyWithActions,
		openWindow:        platform.OpenAppWindow,
		openPath:          platform.OpenPath,
		copyToClipboard:   platform.CopyToClipboard,
		pickFiles:         platform.PickFiles,
		tray:              &systemTray{},
	}
}

// companionTray is the tray icon as the companion drives it.
type companionTray interface {
	Run(cb tray.Callbacks, mode protocol.ReceiveMode) // blocks until Quit
	SetReceiveMode(mode protocol.ReceiveMode)
	SetBusy(busy bool)
	SetStatus(tooltip string)
	Quit()
}

// RunCompanion runs the desktop companion until the user quits it from the tray or
// ctx ends. It shows the tray icon, so it must be called from the main goroutine.
// It never asks the core to quit.
func RunCompanion(ctx context.Context, opts CompanionOptions) error {
	if opts.Client == nil {
		return errors.New("no ChimeraLink core to attach to")
	}
	return newCompanion(opts).run(ctx)
}

// trackedTransfer is what the companion remembers about a transfer.
type trackedTransfer struct {
	dir   transfer.Direction
	kind  protocol.TransferKind
	state transfer.State
	rev   uint64 // Snapshot.Rev of the snapshot it came from (0 = unknown)
	chars int    // length of a received text in characters (0 = unknown)
}

// track returns what the companion remembers about t.
func track(t transfer.Snapshot) trackedTransfer {
	tr := trackedTransfer{dir: t.Direction, kind: t.Kind, state: t.State, rev: t.Rev}
	if isReceivedText(t) {
		tr.chars = utf8.RuneCountInString(t.Text)
	}
	return tr
}

// contentFreeTextBody matches the body of a text notification that doesn't quote the
// text (textNotificationBody): "26 characters", "1 character – copied to the
// clipboard".
var contentFreeTextBody = regexp.MustCompile(`^[0-9]+ characters?(` + regexp.QuoteMeta(textCopiedSuffix) + `)?$`)

// stale reports whether t is older than the tracked snapshot of the same transfer:
// events queued before the "hello" can arrive after it (SPEC §4.3, revisions). A
// snapshot without a revision is never stale.
func (tr trackedTransfer) stale(t transfer.Snapshot) bool {
	return t.Rev != 0 && t.Rev < tr.rev
}

// openRequest is an incoming-request notification that is still on screen.
type openRequest struct{ cancel context.CancelFunc }

type companion struct {
	opts CompanionOptions
	sys  *companionSys
	logf func(format string, args ...any)

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu        sync.Mutex // guards everything below
	stopped   bool       // no new background work (run is shutting down)
	client    *LocalClient
	connected bool
	settings  SettingsView
	known     bool // settings came from the core
	pending   int
	busy      bool
	transfers map[string]trackedTransfer
	requests  map[string]*openRequest
	lastOpen  time.Time
	tooltip   string
}

func newCompanion(opts CompanionOptions) *companion {
	sys := opts.sys
	if sys == nil {
		sys = defaultCompanionSys()
	}
	logf := opts.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &companion{
		opts:      opts,
		sys:       sys,
		logf:      logf,
		client:    opts.Client,
		transfers: map[string]trackedTransfer{},
		requests:  map[string]*openRequest{},
	}
}

// run shows the tray (blocking) while the event stream runs in the background.
func (c *companion) run(parent context.Context) error {
	c.ctx, c.cancel = context.WithCancel(parent)
	defer c.cancel()
	c.updateTooltip()
	c.spawn(c.streamLoop)
	c.spawn(func() {
		<-c.ctx.Done()
		c.sys.tray.Quit()
	})
	if !c.opts.Background {
		c.spawn(func() { c.openWindow(true) })
	}
	c.sys.tray.Run(tray.Callbacks{
		OnOpen:          c.guard(func() { c.openWindow(true) }),
		OnSendFiles:     c.guard(c.sendFiles),
		OnOpenDownloads: c.guard(c.openDownloads),
		OnReceiveMode: func(m protocol.ReceiveMode) {
			if c.ctx.Err() == nil {
				c.setReceiveMode(m)
			}
		},
		OnQuit: c.quit,
	}, c.receiveMode())

	c.mu.Lock()
	c.stopped = true
	for id, r := range c.requests {
		r.cancel()
		delete(c.requests, id)
	}
	c.mu.Unlock()
	c.cancel()
	if !waitTimeout(&c.wg, companionStopWait) {
		c.logf("some tasks were still running when the companion quit")
	}
	c.logf("closed the ChimeraLink icon; the ChimeraLink core keeps running")
	return nil
}

// spawn runs fn on a tracked goroutine unless the companion is shutting down.
func (c *companion) spawn(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return
	}
	c.wg.Go(fn)
}

// guard wraps a tray callback so it does nothing once the companion is closing.
func (c *companion) guard(fn func()) func() {
	return func() {
		if c.ctx.Err() == nil {
			fn()
		}
	}
}

// quit closes the companion (the tray's "Quit ChimeraLink"): the core keeps running.
func (c *companion) quit() { c.sys.tray.Quit() }

// ---- the event stream ----

// streamLoop keeps a desktop event stream open, reconnecting with a growing delay
// (250 ms up to 5 s) while the core is unreachable.
func (c *companion) streamLoop() {
	backoff := companionMinBackoff
	client := c.opts.Client
	for {
		if client == nil {
			if cl, err := c.opts.Find(c.ctx); err == nil {
				client = cl
			}
		}
		if client != nil {
			err := client.DesktopEvents(c.ctx, func(name string, data []byte) error {
				if name == "hello" {
					backoff = companionMinBackoff
				}
				return c.handleEvent(client, name, data)
			})
			if c.ctx.Err() != nil || errors.Is(err, errCompanionDone) {
				return
			}
			c.disconnected(err)
			if c.opts.Find != nil {
				client = nil // look again: a restarted core may use another port
			}
		}
		if !sleepContext(c.ctx, backoff) {
			return
		}
		backoff = min(backoff*2, companionMaxBackoff)
	}
}

// sleepContext sleeps for d; it returns false if ctx ended first.
func sleepContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// handleEvent reacts to one event of the core. It never blocks for long: OS work runs
// on tracked goroutines.
func (c *companion) handleEvent(client *LocalClient, name string, data []byte) error {
	switch name {
	case "hello":
		var st State
		if err := json.Unmarshal(data, &st); err != nil {
			return fmt.Errorf("unexpected hello event: %w", err)
		}
		return c.onHello(client, st)
	case "settings":
		var s SettingsView
		if json.Unmarshal(data, &s) == nil {
			c.onSettings(s)
		}
	case "transfer":
		var t transfer.Snapshot
		if json.Unmarshal(data, &t) == nil {
			c.onTransfer(t)
		}
	case "transfers_cleared":
		c.onCleared()
	case "notify":
		var n shellNotify
		if json.Unmarshal(data, &n) == nil {
			c.onNotify(n)
		}
	case "show":
		c.spawn(func() { c.openWindow(false) })
	case "badge":
		var b shellBadge
		if json.Unmarshal(data, &b) == nil {
			c.mu.Lock()
			c.pending = max(b.Count, 0)
			c.mu.Unlock()
			c.updateTooltip()
		}
	}
	return nil
}

// onHello (re)synchronises with the core after connecting.
func (c *companion) onHello(client *LocalClient, st State) error {
	if st.Env.Shell != "" && st.Env.Shell != string(ModeHeadless) {
		// That core shows its own window, tray and notifications.
		c.logf("the running ChimeraLink (%s mode) has its own icon; closing this one", st.Env.Shell)
		c.quit()
		return errCompanionDone
	}
	c.mu.Lock()
	old := c.client
	c.client, c.connected = client, true
	c.settings, c.known = st.Settings, true
	c.pending = 0
	// The hello replaces what we knew wholesale.
	seen := make(map[string]trackedTransfer, len(st.Transfers))
	var toCopy []transfer.Snapshot
	for _, t := range st.Transfers {
		// A text that arrived while we were disconnected is copied; older ones are not.
		if prev, ok := c.transfers[t.ID]; ok && prev.state != transfer.StateDone && isReceivedText(t) {
			toCopy = append(toCopy, t)
		}
		seen[t.ID] = track(t)
		if t.Direction == transfer.Incoming && t.State == transfer.StatePending {
			c.pending++
		}
	}
	for id, r := range c.requests {
		if tr, ok := seen[id]; !ok || tr.state != transfer.StatePending {
			r.cancel()
			delete(c.requests, id)
		}
	}
	c.transfers = seen
	c.busy = anyActive(seen)
	busy, mode, copyOn := c.busy, st.Settings.ReceiveMode, st.Settings.CopyTextToClipboard
	c.mu.Unlock()
	if old != nil && old != client {
		old.Close()
	}
	c.logf("connected to ChimeraLink %s at %s", st.Env.Version, client.base)
	c.sys.tray.SetReceiveMode(mode)
	c.sys.tray.SetBusy(busy)
	c.updateTooltip()
	if copyOn {
		for _, t := range toCopy {
			c.copyText(t)
		}
	}
	return nil
}

func (c *companion) onSettings(s SettingsView) {
	c.mu.Lock()
	c.settings, c.known = s, true
	c.mu.Unlock()
	c.sys.tray.SetReceiveMode(s.ReceiveMode)
	c.updateTooltip()
}

// onTransfer tracks a transfer: busy state, request notifications that are no longer
// needed, and received text to copy. A snapshot older than the one we hold is
// ignored.
func (c *companion) onTransfer(t transfer.Snapshot) {
	c.mu.Lock()
	prev, seen := c.transfers[t.ID]
	if seen && prev.stale(t) {
		c.mu.Unlock()
		return
	}
	c.transfers[t.ID] = track(t)
	copyIt := isReceivedText(t) && (!seen || prev.state != transfer.StateDone) && c.settings.CopyTextToClipboard
	if t.State != transfer.StatePending {
		if r, ok := c.requests[t.ID]; ok {
			r.cancel() // decided elsewhere (window, CLI, timeout): close the notification
			delete(c.requests, t.ID)
		}
	}
	busy := anyActive(c.transfers)
	changed := busy != c.busy
	c.busy = busy
	c.mu.Unlock()
	if changed {
		c.sys.tray.SetBusy(busy)
		c.updateTooltip()
	}
	if copyIt {
		c.copyText(t)
	}
}

// onCleared forgets finished transfers (the core cleared its list).
func (c *companion) onCleared() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, t := range c.transfers {
		if t.state.Terminal() {
			delete(c.transfers, id)
		}
	}
}

// isReceivedText reports an incoming text snippet that was accepted (its text is
// only present then).
func isReceivedText(t transfer.Snapshot) bool {
	return t.Direction == transfer.Incoming && t.Kind == protocol.KindText && t.State == transfer.StateDone && t.Text != ""
}

func anyActive(m map[string]trackedTransfer) bool {
	for _, t := range m {
		switch t.state {
		case transfer.StatePreparing, transfer.StateWaiting, transfer.StateTransferring:
			return true
		}
	}
	return false
}

// disconnected marks the stream as down.
func (c *companion) disconnected(err error) {
	c.mu.Lock()
	was := c.connected
	c.connected = false
	c.mu.Unlock()
	if was {
		c.logf("lost the connection to ChimeraLink (%v); reconnecting", err)
	}
	c.updateTooltip()
}

// ---- notifications ----

// onNotify shows a notification event of the core.
func (c *companion) onNotify(n shellNotify) {
	c.mu.Lock()
	if c.known && !c.settings.Notifications {
		c.mu.Unlock()
		return
	}
	if n.Category == "request" && protocol.ValidID(n.TransferID) {
		if tr, ok := c.transfers[n.TransferID]; ok && tr.state != transfer.StatePending {
			// Decided already: a late event (the "hello" we got was newer than it).
			c.mu.Unlock()
			return
		}
		ctx, cancel := context.WithCancel(c.ctx)
		r := &openRequest{cancel: cancel}
		if old := c.requests[n.TransferID]; old != nil {
			old.cancel()
		}
		c.requests[n.TransferID] = r
		c.mu.Unlock()
		c.spawn(func() { c.askRequest(ctx, r, n) })
		return
	}
	body := n.Body
	if n.Category == "text" && !contentFreeTextBody.MatchString(body) {
		// A core of an older version quotes the text (often a password). The
		// notification's text ends up on notify-send's command line, which every local
		// user can read: show only its length, or nothing about it.
		if tr, ok := c.transfers[n.TransferID]; ok && tr.chars > 0 {
			body = textNotificationBody(tr.chars, false)
		} else {
			body = "A text snippet"
		}
	}
	c.mu.Unlock()
	url := "chimeralink://open"
	if n.Category == "received" && protocol.ValidID(n.TransferID) {
		url = "chimeralink://reveal/" + n.TransferID
	}
	c.spawn(func() { c.showNotification(platform.Notification{Title: n.Title, Body: body, URL: url}) })
}

// askRequest shows an incoming request with Accept/Decline buttons and carries out
// the user's choice. The notification is withdrawn (ctx) when the request is
// decided elsewhere.
func (c *companion) askRequest(ctx context.Context, r *openRequest, n shellNotify) {
	defer func() {
		r.cancel()
		c.mu.Lock()
		if c.requests[n.TransferID] == r {
			delete(c.requests, n.TransferID)
		}
		c.mu.Unlock()
	}()
	key, err := c.sys.notifyWithActions(ctx, platform.Notification{Title: n.Title, Body: n.Body, URL: "chimeralink://open"}, requestActions)
	switch {
	case errors.Is(err, platform.ErrUnsupported):
		// Shown without buttons (or not at all): the window is where to answer.
		c.mu.Lock()
		open := c.known && c.settings.OpenWindowOnRequest
		c.mu.Unlock()
		if open {
			c.openWindow(false)
		}
	case err != nil:
		if ctx.Err() == nil {
			c.logf("showing the request notification: %v", err)
		}
	case key == "accept":
		c.decide(n.TransferID, true)
	case key == "decline":
		c.decide(n.TransferID, false)
	case key == "default":
		c.openWindow(true)
	}
}

// decide accepts (without trusting) or declines an incoming transfer.
func (c *companion) decide(id string, accept bool) {
	client := c.currentClient()
	ctx, cancel := context.WithTimeout(c.ctx, companionCallTimeout)
	defer cancel()
	var err error
	verb := "accept"
	if accept {
		err = client.Accept(ctx, id, false)
	} else {
		verb = "decline"
		err = client.Decline(ctx, id)
	}
	if err != nil && c.ctx.Err() == nil {
		c.logf("couldn't %s transfer %s: %v", verb, id, err)
		c.showNotification(platform.Notification{Title: version.AppName, Body: fmt.Sprintf("Couldn't %s: %s", verb, errorText(err)), URL: "chimeralink://open"})
	}
}

// errorText returns a local API error's message.
func errorText(err error) string {
	if e, ok := errors.AsType[*APIError](err); ok {
		return e.Message
	}
	return err.Error()
}

func (c *companion) showNotification(n platform.Notification) {
	if err := c.sys.notify(n); err != nil && !errors.Is(err, platform.ErrUnsupported) {
		c.logf("showing a notification: %v", err)
	}
}

// copyText puts a received text snippet on the clipboard.
func (c *companion) copyText(t transfer.Snapshot) {
	text := t.Text
	c.spawn(func() {
		if err := c.sys.copyToClipboard(text); err != nil {
			c.logf("copying received text to the clipboard: %v", err)
		}
	})
}

// ---- window and tray actions ----

// openWindow opens the app window. Automatic opens (user == false) within
// companionOpenDebounce of the previous open are skipped. When the user asks while
// the core is unreachable, StartCore is tried first. The window gets a single-use
// launch URL from the core: the browser's command line is readable by every local
// user, so it never carries the UI token (there is no fallback to UIURL).
func (c *companion) openWindow(user bool) {
	c.mu.Lock()
	now := time.Now()
	if !user && !c.lastOpen.IsZero() && now.Sub(c.lastOpen) < companionOpenDebounce {
		c.mu.Unlock()
		return
	}
	c.lastOpen = now
	connected := c.connected
	c.mu.Unlock()
	if !connected && user && c.opts.StartCore != nil {
		if err := c.opts.StartCore(); err != nil {
			c.logf("starting the ChimeraLink service: %v", err)
		}
		c.waitConnected(companionStartWait)
	}
	ctx, cancel := context.WithTimeout(c.ctx, companionCallTimeout)
	defer cancel()
	u, err := c.currentClient().LaunchURL(ctx)
	if err != nil {
		if c.ctx.Err() != nil {
			return
		}
		c.logf("opening the ChimeraLink window: %v", err)
		if user {
			c.showNotification(platform.Notification{Title: version.AppName, Body: "Couldn't open the ChimeraLink window: " + launchErrorText(err), URL: "chimeralink://open"})
		}
		return
	}
	if err := c.sys.openWindow(u); err != nil {
		c.logf("opening the ChimeraLink window: %s", redactURLSecrets(err.Error())) // a browser may quote the URL
	}
}

// launchErrorText explains why no launch URL could be had.
func launchErrorText(err error) string {
	if e, ok := errors.AsType[*APIError](err); ok {
		return e.Message
	}
	return "ChimeraLink isn't responding. Try again in a moment."
}

// waitConnected waits up to d for the event stream to be connected.
func (c *companion) waitConnected(d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		c.mu.Lock()
		ok := c.connected
		c.mu.Unlock()
		if ok {
			return true
		}
		if !time.Now().Before(deadline) || !sleepContext(c.ctx, 100*time.Millisecond) {
			return false
		}
	}
}

// sendFiles is the tray's "Send Files…": pick, stage in the core, show the window.
func (c *companion) sendFiles() {
	paths, err := c.sys.pickFiles()
	switch {
	case errors.Is(err, platform.ErrUnsupported):
		c.openWindow(true) // the window has its own file chooser
		return
	case err != nil:
		c.logf("file picker: %v", err)
		return
	case len(paths) == 0:
		return // cancelled
	}
	ctx, cancel := context.WithTimeout(c.ctx, companionCallTimeout)
	defer cancel()
	if _, err := c.currentClient().Stage(ctx, paths); err != nil {
		c.logf("staging %d item(s): %v", len(paths), err)
		c.showNotification(platform.Notification{Title: version.AppName, Body: "Couldn't add the files: " + errorText(err), URL: "chimeralink://open"})
		return
	}
	c.openWindow(true)
}

// openDownloads is the tray's "Open Downloads Folder" (opened here: the core may
// have no desktop session).
func (c *companion) openDownloads() {
	c.mu.Lock()
	dir := c.settings.DownloadDir
	c.mu.Unlock()
	if dir == "" {
		c.logf("the download folder isn't known yet (not connected)")
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		c.logf("creating %s: %v", dir, err)
		return
	}
	if err := c.sys.openPath(dir); err != nil {
		c.logf("opening %s: %v", dir, err)
	}
}

// setReceiveMode is the tray's "Receive From": the core saves it and its "settings"
// event moves the checkmark; on failure the checkmark goes back.
func (c *companion) setReceiveMode(m protocol.ReceiveMode) {
	ctx, cancel := context.WithTimeout(c.ctx, companionCallTimeout)
	defer cancel()
	if _, err := c.currentClient().PatchSettings(ctx, SettingsPatch{ReceiveMode: &m}); err != nil {
		c.logf("changing the receive mode: %v", err)
		c.sys.tray.SetReceiveMode(c.receiveMode())
	}
}

func (c *companion) currentClient() *LocalClient {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.client
}

func (c *companion) receiveMode() protocol.ReceiveMode {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.known {
		return protocol.ReceiveEveryone
	}
	return c.settings.ReceiveMode
}

// updateTooltip shows the current state in the tray tooltip.
func (c *companion) updateTooltip() {
	c.mu.Lock()
	text := companionTooltip(c.connected, c.pending, c.busy, c.settings.ReceiveMode)
	changed := text != c.tooltip
	c.tooltip = text
	c.mu.Unlock()
	if changed {
		c.sys.tray.SetStatus(text)
	}
}

// companionTooltip describes the companion's state: connection, waiting requests,
// activity, receive mode.
func companionTooltip(connected bool, pending int, busy bool, mode protocol.ReceiveMode) string {
	var s string
	switch {
	case !connected:
		return "ChimeraLink — not connected"
	case pending == 1:
		s = "ChimeraLink — 1 request waiting"
	case pending > 1:
		s = fmt.Sprintf("ChimeraLink — %d requests waiting", pending)
	case busy:
		s = "ChimeraLink — transferring…"
	case mode == protocol.ReceiveTrusted:
		s = "ChimeraLink — receiving from trusted devices only"
	case mode == protocol.ReceiveOff:
		s = "ChimeraLink — receiving off"
	default:
		s = "ChimeraLink — receiving from everyone"
	}
	return s + companionServiceNote
}
