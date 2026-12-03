//go:build !darwin && !windows && !linux

package platform

import (
	"os"
	"path/filepath"
	"time"

	"chimeralink/internal/protocol"
)

// Minimal implementation for operating systems ChimeraLink does not target (BSDs, …):
// paths and URLs are opened with xdg-open when present, everything else reports
// ErrUnsupported.

const currentOS = protocol.PlatformOther

func deviceName() string {
	h, _ := os.Hostname()
	return h
}

func deviceKind() string { return "unknown" }

func defaultDownloadDir() string {
	home, err := homeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, "Downloads")
}

func configDir() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "chimeralink"), nil
}

// xdgOpen opens target with xdg-open when available.
func xdgOpen(target string) error {
	p, ok := lookPath("xdg-open")
	if !ok {
		return ErrUnsupported
	}
	cmd := newCommand(p, target)
	setDir(cmd, detachedDir())
	detach(cmd)
	return startBackground(cmd, 3*time.Second, true)
}

func openAppWindow(u string) error { return xdgOpen(u) }

func openURL(u string) error { return xdgOpen(u) }

func reveal(p string) error { return xdgOpen(filepath.Dir(p)) }

func openPath(p string) error { return xdgOpen(p) }

func notify(Notification) error { return ErrUnsupported }

func copyToClipboard(string) error { return ErrUnsupported }

func readClipboard() (string, error) { return "", ErrUnsupported }

func pickFiles() ([]string, error) { return nil, ErrUnsupported }

func pickFolders() ([]string, error) { return nil, ErrUnsupported }

func pickDirectory(string) (string, error) { return "", ErrUnsupported }

func keepAwake(bool) {}

func setLaunchAtLogin(bool) error { return ErrUnsupported }

func launchAtLogin() bool { return false }

func installIntegrations() (InstallResult, error) { return InstallResult{}, ErrUnsupported }

func removeIntegrations() error { return ErrUnsupported }

func installLocation() string { return "" }

func selfInstallWith(InstallOptions) (InstallResult, error) { return InstallResult{}, ErrUnsupported }

func uninstall() error { return ErrUnsupported }

func registerURLScheme() error { return ErrUnsupported }

func repairFirewall() error { return ErrUnsupported }

func networkWarnings() []string { return nil }

func attachConsole() {}
