//go:build !linux

package platform

import (
	"context"
	"errors"
	"runtime"
	"testing"
)

// The §8 session API outside Linux: documented fallbacks, nothing shown or started.
func TestSessionAPIOutsideLinux(t *testing.T) {
	key, err := NotifyWithActions(context.Background(), Notification{Title: "x"}, []Action{{"accept", "Accept"}})
	if key != "" || !errors.Is(err, ErrUnsupported) {
		t.Errorf("NotifyWithActions = %q, %v", key, err)
	}
	if ServiceInstalled() || ServiceActive() {
		t.Error("service reported outside Linux")
	}
	if err := StartService(false); !errors.Is(err, ErrUnsupported) {
		t.Errorf("StartService = %v", err)
	}
	if err := StartService(true); !errors.Is(err, ErrUnsupported) {
		t.Errorf("StartService(restart) = %v", err)
	}
	if err := StopService(); !errors.Is(err, ErrUnsupported) {
		t.Errorf("StopService = %v", err)
	}
	if err := StopUISocket(); !errors.Is(err, ErrUnsupported) {
		t.Errorf("StopUISocket = %v", err)
	}
	switch runtime.GOOS {
	case "darwin":
		if !HasDesktopSession() {
			t.Error("HasDesktopSession = false on macOS")
		}
		if got := DefaultInstallOptions(); got != (InstallOptions{}) {
			t.Errorf("DefaultInstallOptions = %+v", got)
		}
		res, err := SelfInstallWith(InstallOptions{Service: true, Autostart: true})
		if !errors.Is(err, ErrUnsupported) || res.Installed == nil || res.Notes == nil {
			t.Errorf("SelfInstallWith = %+v, %v", res, err)
		}
	case "windows":
		if !HasDesktopSession() {
			t.Error("HasDesktopSession = false on Windows")
		}
		if got := DefaultInstallOptions(); got != (InstallOptions{Autostart: true}) {
			t.Errorf("DefaultInstallOptions = %+v", got)
		}
	default:
		t.Setenv("DISPLAY", "")
		t.Setenv("WAYLAND_DISPLAY", "")
		if HasDesktopSession() {
			t.Error("HasDesktopSession without a display")
		}
	}
}
