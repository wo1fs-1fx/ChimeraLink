//go:build !linux

package platform

import (
	"context"
	"os"
	"runtime"
)

// The background service and notifications with buttons exist only on Linux
// (docs/SPEC.md §8). macOS has the Swift shell; Windows keeps its tray app.

func notifyWithActions(context.Context, Notification, []Action) (string, error) {
	return "", ErrUnsupported
}

func hasDesktopSession() bool {
	switch runtime.GOOS {
	case "darwin", "windows":
		return true
	}
	// Other unix systems (BSDs) use X11/Wayland like Linux.
	return os.Getenv("WAYLAND_DISPLAY") != "" || os.Getenv("DISPLAY") != ""
}

func desktopReachable() bool { return hasDesktopSession() }

func defaultInstallOptions() InstallOptions {
	if runtime.GOOS == "windows" {
		return InstallOptions{Autostart: true}
	}
	return InstallOptions{}
}

func serviceInstalled() bool { return false }

func serviceActive() bool { return false }

func startService(bool) error { return ErrUnsupported }

func stopService() error { return ErrUnsupported }

func stopUISocket() error { return ErrUnsupported }
