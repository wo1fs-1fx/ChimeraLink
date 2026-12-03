//go:build windows || linux

package tray

import (
	"log"
	"runtime"
	"sync"

	"fyne.io/systray"

	"chimeralink/internal/protocol"
)

// menu holds the systray items once built. mu also serialises every call that changes
// systray state (fyne.io/systray item fields are not synchronised).
var menu struct {
	mu       sync.Mutex
	built    bool // false before the menu exists and again once quitting
	everyone *systray.MenuItem
	trusted  *systray.MenuItem
	off      *systray.MenuItem
}

// runNative runs the systray event loop until it is told to quit.
func runNative(cb Callbacks) {
	// The native loop must stay on the thread that created the icon/window. (systray
	// already locks the main goroutine; locking again is harmless and protects callers
	// that ignore the "main goroutine" rule.)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	ready := make(chan struct{})      // closed when onReady has finished
	nativeDone := make(chan struct{}) // closed when systray.Run has returned
	defer func() {
		close(nativeDone)
		if r := recover(); r != nil {
			// e.g. fyne.io/systray on Linux dereferences a nil D-Bus connection at exit
			// when the session bus was unreachable.
			log.Printf("tray: native loop stopped: %v", r)
		}
	}()

	prepareNative(cb)
	go func() {
		select {
		case <-quitCh:
			requestNativeQuit(ready, nativeDone)
		case <-nativeDone:
		}
	}()
	systray.Run(func() { onReady(cb, ready) }, nil)
}

// onReady builds the menu (systray calls it in its own goroutine once the icon exists).
func onReady(cb Callbacks, ready chan struct{}) {
	defer close(ready)
	defer func() {
		if r := recover(); r != nil {
			log.Printf("tray: menu setup failed: %v", r)
		}
	}()
	if quitting() {
		return
	}
	menu.mu.Lock()
	defer menu.mu.Unlock()

	mode, _ := snapshot()
	systray.SetIcon(trayIcon)
	systray.SetTooltip(currentTooltip())

	open := systray.AddMenuItem("Open ChimeraLink", "Open the ChimeraLink window")
	send := systray.AddMenuItem("Send Files…", "Choose files to send to a nearby device")
	systray.AddSeparator()
	receive := systray.AddMenuItem("Receive From", "Choose who can send you files")
	menu.everyone = receive.AddSubMenuItemCheckbox("Everyone", "Ask before accepting from new devices", mode == protocol.ReceiveEveryone)
	menu.trusted = receive.AddSubMenuItemCheckbox("Trusted Devices Only", "Only accept from trusted devices", mode == protocol.ReceiveTrusted)
	menu.off = receive.AddSubMenuItemCheckbox("No One", "Decline everything", mode == protocol.ReceiveOff)
	downloads := systray.AddMenuItem("Open Downloads Folder", "Show received files")
	systray.AddSeparator()
	quit := systray.AddMenuItem("Quit ChimeraLink", "Stop ChimeraLink on this computer")
	menu.built = true

	go watch(open.ClickedCh, cb.OnOpen)
	go watch(send.ClickedCh, cb.OnSendFiles)
	go watch(downloads.ClickedCh, cb.OnOpenDownloads)
	go watch(quit.ClickedCh, cb.OnQuit)
	for item, m := range map[*systray.MenuItem]protocol.ReceiveMode{
		menu.everyone: protocol.ReceiveEveryone,
		menu.trusted:  protocol.ReceiveTrusted,
		menu.off:      protocol.ReceiveOff,
	} {
		go watch(item.ClickedCh, modeHandler(m, cb.OnReceiveMode))
	}
}

// modeMu keeps "Receive From" clicks in order (checkmarks and reports agree).
var modeMu sync.Mutex

// modeHandler returns the click handler of a "Receive From" item: it moves the
// checkmark at once and reports the mode to the app.
func modeHandler(m protocol.ReceiveMode, report func(protocol.ReceiveMode)) func() {
	return func() {
		modeMu.Lock()
		defer modeMu.Unlock()
		setMode(m)
		refresh()
		if report != nil {
			report(m)
		}
	}
}

// watch handles clicks of one menu item until Quit. systray drops clicks nobody is
// waiting for, so fn runs in its own goroutine and the loop keeps listening.
func watch(clicked <-chan struct{}, fn func()) {
	for {
		select {
		case _, ok := <-clicked:
			if !ok {
				return
			}
			spawn(fn)
		case <-quitCh:
			return
		}
	}
}

// refresh applies the current mode/busy state to the checkmarks and the tooltip.
func refresh() {
	if quitting() {
		return
	}
	menu.mu.Lock()
	defer menu.mu.Unlock()
	if !menu.built {
		return
	}
	mode, _ := snapshot()
	setChecked(menu.everyone, mode == protocol.ReceiveEveryone)
	setChecked(menu.trusted, mode == protocol.ReceiveTrusted)
	setChecked(menu.off, mode == protocol.ReceiveOff)
	systray.SetTooltip(currentTooltip())
}

// setChecked sets an item's checkmark (always re-applied: some Linux hosts toggle the
// visual state locally on click).
func setChecked(item *systray.MenuItem, on bool) {
	if on {
		item.Check()
	} else {
		item.Uncheck()
	}
}

// unbuildMenu stops further menu updates; called right before the native loop is told
// to quit so no update races with the teardown.
func unbuildMenu() {
	menu.mu.Lock()
	menu.built = false
	menu.mu.Unlock()
}
