// Package tray shows the ChimeraLink status icon on Windows and Linux (fyne.io/systray;
// StatusNotifierItem on Linux). On macOS the Swift shell owns the menu bar item, so the
// darwin implementation is a no-op whose Run simply blocks until Quit.
//
// The exported API in this file is frozen. tray_systray.go (windows || linux) drives
// fyne.io/systray; tray_other.go covers every other OS. fyne.io/systray is never
// imported on darwin (it needs cgo there).
package tray

import (
	"log"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"chimeralink/internal/protocol"
)

// Callbacks are invoked from the tray's goroutine; they must not block.
//
// Each callback actually runs in a new goroutine, so a slow callback never blocks the
// tray. Nil callbacks are ignored.
type Callbacks struct {
	OnOpen          func()                     // "Open ChimeraLink" and left-click on the icon
	OnSendFiles     func()                     // "Send Files…"
	OnOpenDownloads func()                     // "Open Downloads Folder"
	OnReceiveMode   func(protocol.ReceiveMode) // "Receive From" → Everyone / Trusted Devices Only / No One
	OnQuit          func()                     // "Quit ChimeraLink"
}

// state is the tray state shared by the exported functions and the implementation.
var state struct {
	mu      sync.Mutex
	running bool // Run has been called
	mode    protocol.ReceiveMode
	busy    bool
	status  string // tooltip set with SetStatus ("" = derived from mode/busy)
}

var (
	quitOnce sync.Once
	quitCh   = make(chan struct{}) // closed by Quit
)

// Supported reports whether a tray icon can be shown (windows/linux builds; on Linux
// also requires a session D-Bus, i.e. $DBUS_SESSION_BUS_ADDRESS or a graphical
// session).
func Supported() bool { return supported() }

// Run shows the tray icon (tooltip "ChimeraLink", icon from icons/tray.ico on Windows and
// icons/tray.png on Linux) with the menu described by Callbacks, reflecting mode in the
// "Receive From" checkmarks, and blocks until Quit is called. It must be called from the
// main goroutine. If !Supported(), it just blocks until Quit.
//
// Run returns immediately when Quit was already called. A second concurrent Run only
// blocks until Quit. An invalid mode is shown as Everyone.
func Run(cb Callbacks, mode protocol.ReceiveMode) {
	if quitting() {
		return
	}
	state.mu.Lock()
	if state.running {
		state.mu.Unlock()
		<-quitCh
		return
	}
	state.running = true
	state.mode = normalizeMode(mode)
	state.mu.Unlock()

	if supported() {
		runNative(cb)
	}
	<-quitCh
}

// SetReceiveMode updates the checkmarks and tooltip ("ChimeraLink — receiving from
// everyone" / "… trusted devices only" / "… receiving off"). Safe from any goroutine,
// no-op before Run.
func SetReceiveMode(mode protocol.ReceiveMode) {
	state.mu.Lock()
	if !state.running {
		state.mu.Unlock()
		return
	}
	state.mode = normalizeMode(mode)
	state.mu.Unlock()
	refresh()
}

// SetBusy switches the tooltip to "ChimeraLink — transferring…" while busy is true.
// Safe from any goroutine, no-op before Run.
func SetBusy(busy bool) {
	state.mu.Lock()
	if !state.running {
		state.mu.Unlock()
		return
	}
	state.busy = busy
	state.mu.Unlock()
	refresh()
}

// SetStatus shows status as the icon tooltip instead of the receive-mode / busy text,
// e.g. "ChimeraLink — not connected" or "ChimeraLink — 2 requests waiting" (desktop companion,
// docs/SPEC.md §8.1); "" restores the default tooltip. The text is cut to one line of
// at most 120 characters. Unlike the other setters it may be called before Run (the
// status is shown once the icon appears). Safe from any goroutine.
func SetStatus(status string) {
	status = cleanStatus(status)
	state.mu.Lock()
	state.status = status
	running := state.running
	state.mu.Unlock()
	if running {
		refresh()
	}
}

// Quit removes the icon and makes Run return. Idempotent; safe from any goroutine.
// It may be called before Run (Run then returns at once) or while Run is still
// starting up.
func Quit() { quitOnce.Do(func() { close(quitCh) }) }

// quitting reports whether Quit has been called.
func quitting() bool {
	select {
	case <-quitCh:
		return true
	default:
		return false
	}
}

// snapshot returns the current receive mode and busy flag.
func snapshot() (protocol.ReceiveMode, bool) {
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.mode, state.busy
}

// currentTooltip returns the tooltip for the current state: the status set with
// SetStatus, else the receive-mode / busy text.
func currentTooltip() string {
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.status != "" {
		return state.status
	}
	return tooltip(state.mode, state.busy)
}

// maxStatusRunes keeps a status within the tooltip limits of every platform (Windows:
// 127 characters).
const maxStatusRunes = 120

// cleanStatus makes s a single line without control characters, at most
// maxStatusRunes runes long (ending in "…" when cut).
func cleanStatus(s string) string {
	s = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "\uFFFD"))), " ")
	if utf8.RuneCountInString(s) <= maxStatusRunes {
		return s
	}
	r := []rune(s)
	return string(r[:maxStatusRunes-1]) + "…"
}

// setMode records a mode chosen in the menu.
func setMode(mode protocol.ReceiveMode) {
	state.mu.Lock()
	state.mode = normalizeMode(mode)
	state.mu.Unlock()
}

// normalizeMode maps unknown modes to ReceiveEveryone (the protocol default) so that
// exactly one "Receive From" item is always checked.
func normalizeMode(m protocol.ReceiveMode) protocol.ReceiveMode {
	if m.Valid() {
		return m
	}
	return protocol.ReceiveEveryone
}

// tooltip returns the icon tooltip for the given state.
func tooltip(mode protocol.ReceiveMode, busy bool) string {
	if busy {
		return "ChimeraLink — transferring…"
	}
	switch mode {
	case protocol.ReceiveTrusted:
		return "ChimeraLink — receiving from trusted devices only"
	case protocol.ReceiveOff:
		return "ChimeraLink — receiving off"
	default:
		return "ChimeraLink — receiving from everyone"
	}
}

// safeCall runs fn, logging instead of crashing if it panics.
func safeCall(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("tray: callback panicked: %v", r)
		}
	}()
	fn()
}

// spawn runs fn (if non-nil) in a new goroutine so the tray never waits for it.
func spawn(fn func()) {
	if fn != nil {
		go safeCall(fn)
	}
}
