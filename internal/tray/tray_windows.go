//go:build windows

package tray

import (
	_ "embed"
	"sync/atomic"
	"time"

	"fyne.io/systray"
	"golang.org/x/sys/windows"
)

//go:embed icons/tray.ico
var trayIcon []byte

var (
	procPostThreadMessage = windows.NewLazySystemDLL("user32.dll").NewProc("PostThreadMessageW")

	// loopThread is the id of the OS thread running the systray message loop.
	loopThread atomic.Uint32
)

// wmQuit is the WM_QUIT message.
const wmQuit = 0x0012

// supported: the notification area always exists on Windows.
func supported() bool { return true }

// prepareNative runs on the loop thread right before systray.Run.
func prepareNative(cb Callbacks) {
	loopThread.Store(windows.GetCurrentThreadId())
	// Left click opens the window; right click shows the menu. Without an OnOpen
	// callback the left click keeps showing the menu too (systray default).
	if open := cb.OnOpen; open != nil {
		systray.SetOnTapped(func() { spawn(open) })
	}
}

// requestNativeQuit ends the message loop. systray.Quit must only be called once the
// tray is registered (fyne.io/systray would otherwise call a nil exit callback), so it
// waits for onReady; if initialisation failed and the menu never appears, or the
// window does not close, WM_QUIT is posted to the loop thread directly.
func requestNativeQuit(ready, nativeDone <-chan struct{}) {
	select {
	case <-ready:
		unbuildMenu()
		systray.Quit()
		select {
		case <-nativeDone:
			return
		case <-time.After(3 * time.Second):
		}
	case <-nativeDone:
		return
	case <-time.After(3 * time.Second):
	}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		if procPostThreadMessage.Find() == nil {
			_, _, _ = procPostThreadMessage.Call(uintptr(loopThread.Load()), wmQuit, 0, 0)
		}
		select {
		case <-nativeDone:
			return
		case <-ticker.C:
		}
	}
}
