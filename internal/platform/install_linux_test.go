//go:build linux

package platform

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tempXDG points HOME and the XDG base directories at a temporary tree (and the config
// directory at its default place inside it: $CHIMERALINK_HOME is cleared).
func tempXDG(t *testing.T) (home string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("CHIMERALINK_HOME", "")
	return home
}

func TestLinuxDirectories(t *testing.T) {
	home := tempXDG(t)
	t.Setenv("CHIMERALINK_HOME", "")
	if got, err := ConfigDir(); err != nil || got != filepath.Join(home, ".config", "chimeralink") {
		t.Errorf("ConfigDir = %q, %v", got, err)
	}
	t.Setenv("XDG_CONFIG_HOME", "relative/ignored")
	if got, _ := ConfigDir(); got != filepath.Join(home, ".config", "chimeralink") {
		t.Errorf("relative XDG_CONFIG_HOME not ignored: %q", got)
	}
	if got := DefaultDownloadDir(); got != filepath.Join(home, "Downloads") {
		t.Errorf("DefaultDownloadDir without user-dirs = %q", got)
	}
	cfg := filepath.Join(home, ".config")
	if err := os.MkdirAll(cfg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "user-dirs.dirs"), []byte("XDG_DOWNLOAD_DIR=\"$HOME/Téléchargements\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := DefaultDownloadDir(); got != filepath.Join(home, "Téléchargements") {
		t.Errorf("DefaultDownloadDir = %q", got)
	}
	if got := InstallLocation(); got != filepath.Join(home, ".local", "bin", "chimeralink") {
		t.Errorf("InstallLocation = %q", got)
	}
	if IsInstalled() {
		t.Error("test binary reported as installed")
	}
}

func TestLinuxIntegrationFiles(t *testing.T) {
	home := tempXDG(t)
	if err := os.MkdirAll(filepath.Join(home, ".local", "share", "nemo"), 0o755); err != nil {
		t.Fatal(err)
	}
	lp, err := linuxLocations()
	if err != nil {
		t.Fatal(err)
	}
	exe := "/opt/Chimera Link/chimeralink"
	res, err := installIntegrationsFor(lp, exe)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Installed) == 0 {
		t.Error("nothing reported as installed")
	}
	modes := map[string]os.FileMode{
		lp.mainDesktop: 0o644, lp.sendDesktop: 0o644, lp.icon: 0o644,
		lp.nautilus: 0o755, lp.nemo: 0o755, lp.dolphin: 0o755,
	}
	for p, want := range modes {
		fi, err := os.Stat(p)
		if err != nil {
			t.Errorf("%s: %v", p, err)
			continue
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s: mode %v, want %v", p, fi.Mode().Perm(), want)
		}
	}
	if fileExists(lp.caja) {
		t.Error("Caja script installed although Caja is absent")
	}
	data, _ := os.ReadFile(lp.nautilus)
	if !strings.Contains(string(data), `exec '/opt/Chimera Link/chimeralink' send "$@"`) {
		t.Errorf("script = %s", data)
	}
	if err := removeIntegrations(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{lp.sendDesktop, lp.nautilus, lp.nemo, lp.dolphin} {
		if fileExists(p) {
			t.Errorf("%s not removed", p)
		}
	}
	if !fileExists(lp.mainDesktop) {
		t.Error("launcher removed by RemoveIntegrations")
	}
}

func TestLinuxLaunchAtLogin(t *testing.T) {
	home := tempXDG(t)
	if LaunchAtLogin() {
		t.Fatal("enabled before registration")
	}
	if err := SetLaunchAtLogin(true); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(home, ".config", "autostart", "chimeralink.desktop")
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "--background") || !strings.Contains(string(data), "X-GNOME-Autostart-enabled=true") {
		t.Errorf("autostart entry = %s", data)
	}
	if !LaunchAtLogin() {
		t.Fatal("LaunchAtLogin false after enabling")
	}
	if err := SetLaunchAtLogin(false); err != nil || LaunchAtLogin() {
		t.Fatalf("disable: %v", err)
	}
}

func TestLinuxDeviceInfo(t *testing.T) {
	if DeviceName() == "" {
		t.Error("empty device name")
	}
	switch k := DeviceKind(); k {
	case "laptop", "desktop", "server", "unknown":
	default:
		t.Errorf("DeviceKind = %q", k)
	}
}

func TestLinuxWithoutDisplay(t *testing.T) {
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "")
	if _, err := PickFiles(); !errors.Is(err, ErrUnsupported) {
		t.Errorf("PickFiles without a display = %v", err)
	}
	if _, err := PickDirectory("x"); !errors.Is(err, ErrUnsupported) {
		t.Errorf("PickDirectory without a display = %v", err)
	}
	if err := CopyToClipboard("x"); !errors.Is(err, ErrUnsupported) {
		t.Errorf("CopyToClipboard without a display = %v", err)
	}
	if _, err := ReadClipboard(); !errors.Is(err, ErrUnsupported) {
		t.Errorf("ReadClipboard without a display = %v", err)
	}
	KeepAwake(true) // best effort; must not fail or hang without systemd
	KeepAwake(false)
	if w := NetworkWarnings(); w != nil {
		t.Errorf("NetworkWarnings = %q", w)
	}
}
