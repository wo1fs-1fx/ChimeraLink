//go:build linux

package tray

import (
	_ "embed"
	"os"
	"path/filepath"

	"fyne.io/systray"
)

//go:embed icons/tray.png
var trayIcon []byte

// supported reports whether a session D-Bus (needed for StatusNotifierItem) exists.
func supported() bool {
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") != "" {
		return true
	}
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		if _, err := os.Stat(filepath.Join(dir, "bus")); err == nil {
			return true
		}
	}
	return false
}

// prepareNative runs right before systray.Run. The title doubles as the
// StatusNotifierItem id; it only stores a string (no D-Bus traffic yet). Left click
// keeps the default behaviour on Linux: it opens the menu.
func prepareNative(Callbacks) {
	systray.SetTitle("ChimeraLink")
}

// requestNativeQuit ends the event loop. On Linux systray.Quit only closes a channel,
// so it is safe at any time, even before the tray finished starting.
func requestNativeQuit(_, _ <-chan struct{}) {
	unbuildMenu()
	systray.Quit()
}
