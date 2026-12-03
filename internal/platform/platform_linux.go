//go:build linux

package platform

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"chimeralink/internal/protocol"
)

const currentOS = protocol.PlatformLinux

// chromiumBrowsers are tried in order by OpenAppWindow (--app gives a chromeless window).
var chromiumBrowsers = []string{
	"google-chrome", "google-chrome-stable", "chromium", "chromium-browser",
	"microsoft-edge", "microsoft-edge-stable", "brave-browser", "brave",
}

func deviceName() string {
	if p, ok := lookPath("hostnamectl"); ok {
		if out, err := run(p, []string{"--pretty"}, runOpts{timeout: 3 * time.Second}); err == nil {
			if s := strings.TrimSpace(string(out)); s != "" && !strings.Contains(s, "\n") {
				return s
			}
		}
	}
	if data, err := os.ReadFile("/etc/machine-info"); err == nil {
		if v := strings.TrimSpace(envFileValue(data, "PRETTY_HOSTNAME")); v != "" {
			return v
		}
	}
	h, _ := os.Hostname()
	return h
}

func deviceKind() string {
	if hasSystemBattery() || laptopChassis() {
		return "laptop"
	}
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" && !graphicalTarget() {
		return "server"
	}
	return "desktop"
}

// hasSystemBattery reports whether /sys/class/power_supply has a system battery
// (BAT*, type Battery, not the battery of a peripheral such as a mouse).
func hasSystemBattery() bool {
	matches, _ := filepath.Glob("/sys/class/power_supply/BAT*")
	for _, m := range matches {
		if typ, err := os.ReadFile(filepath.Join(m, "type")); err == nil && strings.TrimSpace(string(typ)) != "Battery" {
			continue
		}
		if scope, err := os.ReadFile(filepath.Join(m, "scope")); err == nil && strings.TrimSpace(string(scope)) == "Device" {
			continue
		}
		return true
	}
	return false
}

// laptopChassis reports whether the DMI chassis type is a portable one (SMBIOS:
// 8 Portable, 9 Laptop, 10 Notebook, 14 Sub Notebook, 31 Convertible, 32 Detachable).
func laptopChassis() bool {
	data, err := os.ReadFile("/sys/class/dmi/id/chassis_type")
	if err != nil {
		return false
	}
	switch n, _ := strconv.Atoi(strings.TrimSpace(string(data))); n {
	case 8, 9, 10, 14, 31, 32:
		return true
	}
	return false
}

// graphicalTarget reports whether systemd's default target is graphical.target.
func graphicalTarget() bool {
	for _, p := range []string{"/etc/systemd/system/default.target", "/usr/lib/systemd/system/default.target", "/lib/systemd/system/default.target"} {
		if _, err := os.Lstat(p); err != nil {
			continue
		}
		resolved, err := filepath.EvalSymlinks(p)
		if err != nil {
			return false
		}
		return filepath.Base(resolved) == "graphical.target"
	}
	return false
}

// xdgConfigHome returns $XDG_CONFIG_HOME when absolute, else ~/.config.
func xdgConfigHome() (string, error) {
	if v := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(v) {
		return v, nil
	}
	home, err := homeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config"), nil
}

// xdgDataHome returns $XDG_DATA_HOME when absolute, else ~/.local/share.
func xdgDataHome() (string, error) {
	if v := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(v) {
		return v, nil
	}
	home, err := homeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "share"), nil
}

func defaultDownloadDir() string {
	home, err := homeDir()
	if err != nil {
		return ""
	}
	if cfg, err := xdgConfigHome(); err == nil {
		if data, err := os.ReadFile(filepath.Join(cfg, "user-dirs.dirs")); err == nil {
			if dir := parseUserDirs(data, home, "DOWNLOAD"); dir != "" {
				return dir
			}
		}
	}
	return filepath.Join(home, "Downloads")
}

func configDir() (string, error) {
	cfg, err := xdgConfigHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(cfg, "chimeralink"), nil
}

// hasDisplay reports whether a graphical session is reachable.
func hasDisplay() bool {
	return os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""
}

// chromiumAppArgs returns the browser arguments that open u in a chromeless app window
// whose window class (X11 WM_CLASS, Wayland app_id) is ChimeraLink, matching the launcher's
// StartupWMClass.
func chromiumAppArgs(u string) []string {
	return []string{"--app=" + u, "--class=" + appWindowClass, "--window-size=1000,720"}
}

// openAppWindow starts the first Chromium-family browser found with chromiumAppArgs,
// else hands u to xdg-open. The browser is started directly (no shell, the URL is one
// argv element), in its own session so it outlives ChimeraLink, and with this process's
// environment (WAYLAND_DISPLAY, DISPLAY, XDG_RUNTIME_DIR, DBUS_SESSION_BUS_ADDRESS, …),
// which is what lets a desktop companion started inside a GNOME Wayland session open a
// native window. Like every long-lived GUI helper (guiHelper) it runs in the home
// directory and, when this process is a systemd unit, in a systemd scope of its own.
func openAppWindow(u string) error {
	var lastErr error
	for _, name := range chromiumBrowsers {
		p, ok := lookPath(name)
		if !ok {
			continue
		}
		cmd := guiHelper(p, chromiumAppArgs(u)...)
		// A browser that is already running hands the URL over and exits at once; a
		// new browser keeps running. Either way an early non-zero exit is a failure.
		if err := startBackground(cmd, 2*time.Second, true); err != nil {
			lastErr = err
			continue
		}
		return nil
	}
	if err := openURL(u); err != nil {
		if lastErr != nil {
			return lastErr
		}
		return err
	}
	return nil
}

// xdgOpen opens target (URL or absolute path) with the desktop's default handler
// (xdg-open, else gio open). The application it launches may run for a long time, so
// it is started as a long-lived GUI helper (guiHelper), without pipes
// (startBackground): it often inherits xdg-open's stdout and stderr.
func xdgOpen(target string) error {
	p, ok := lookPath("xdg-open")
	if !ok {
		if gio, ok := lookPath("gio"); ok {
			return startBackground(guiHelper(gio, "open", target), 3*time.Second, true)
		}
		return ErrUnsupported
	}
	return startBackground(guiHelper(p, target), 3*time.Second, true)
}

func openURL(u string) error { return xdgOpen(u) }

func openPath(p string) error { return xdgOpen(p) }

// reveal asks the file manager to select p via org.freedesktop.FileManager1.ShowItems,
// falling back to opening the parent directory.
func reveal(p string) error {
	if dbusSend, ok := lookPath("dbus-send"); ok {
		_, err := run(dbusSend, []string{
			"--session", "--print-reply=literal", "--reply-timeout=8000",
			"--dest=org.freedesktop.FileManager1", "--type=method_call",
			"/org/freedesktop/FileManager1", "org.freedesktop.FileManager1.ShowItems",
			"array:string:" + fileURI(p), "string:",
		}, runOpts{timeout: 10 * time.Second, env: sessionEnv()})
		if err == nil {
			return nil
		}
	}
	return xdgOpen(filepath.Dir(p))
}

func notify(n Notification) error {
	p, ok := lookPath("notify-send")
	if !ok {
		return ErrUnsupported
	}
	args := []string{"--app-name=ChimeraLink", "--icon=" + notifyIcon(), "--", n.Title, markupEscape(n.Body)}
	_, err := run(p, args, runOpts{timeout: actionTimeout, env: sessionEnv()})
	return err
}

// clipboardTool describes one clipboard helper command line.
type clipboardTool struct {
	copy, paste []string
}

// clipboardTools returns the usable clipboard helpers in preference order: wl-clipboard
// on Wayland, then xclip and xsel on X11 (also XWayland).
func clipboardTools() []clipboardTool {
	var tools []clipboardTool
	if sessionValue("WAYLAND_DISPLAY") != "" {
		if c, ok := lookPath("wl-copy"); ok {
			if p, ok := lookPath("wl-paste"); ok {
				tools = append(tools, clipboardTool{copy: []string{c}, paste: []string{p, "--no-newline", "--type", "text"}})
			}
		}
	}
	if sessionValue("DISPLAY") != "" {
		if x, ok := lookPath("xclip"); ok {
			tools = append(tools, clipboardTool{copy: []string{x, "-selection", "clipboard", "-in"}, paste: []string{x, "-selection", "clipboard", "-out"}})
		}
		if x, ok := lookPath("xsel"); ok {
			tools = append(tools, clipboardTool{copy: []string{x, "--clipboard", "--input"}, paste: []string{x, "--clipboard", "--output"}})
		}
	}
	return tools
}

func copyToClipboard(text string) error {
	tools := clipboardTools()
	if len(tools) == 0 {
		return ErrUnsupported
	}
	var errs []error
	for _, t := range tools {
		// The helpers fork a daemon that keeps owning the selection; it inherits no
		// output pipes of ours (discard: stdout is the null device, stderr an unlinked
		// file that explains a failure, systemd-run's included), so run returns as soon
		// as the foreground part exits. The daemon is long-lived: home directory, and a
		// scope of its own when this process is a systemd unit (see guiHelper).
		name, args := inOwnScope(t.copy[0], t.copy[1:])
		_, err := run(name, args, runOpts{timeout: actionTimeout, stdin: []byte(text), discard: true, env: sessionEnv(), dir: detachedDir()})
		if err == nil {
			return nil
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func readClipboard() (string, error) {
	tools := clipboardTools()
	if len(tools) == 0 {
		return "", ErrUnsupported
	}
	var errs []error
	for _, t := range tools {
		out, err := run(t.paste[0], t.paste[1:], runOpts{timeout: actionTimeout, maxOut: maxClipboardBytes, env: sessionEnv()})
		if err == nil {
			return string(out), nil
		}
		if isEmptyClipboardError(err) {
			return "", nil
		}
		errs = append(errs, err)
	}
	return "", errors.Join(errs...)
}

// isEmptyClipboardError reports whether a paste helper failed only because the
// clipboard holds no text.
func isEmptyClipboardError(err error) bool {
	msg := strings.ToLower(stderrOf(err))
	for _, s := range []string{"nothing is copied", "no suitable type", "no selection", "not available", "target string not available"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// pickerKind selects which dialog a picker shows.
type pickerKind int

const (
	pickFilesKind pickerKind = iota
	pickFoldersKind
	pickDirectoryKind
)

// runLinuxPicker shows a zenity or kdialog picker. Paths are separated by newlines (the
// only character zenity/kdialog cannot escape); each one must exist.
func runLinuxPicker(kind pickerKind, title string) ([]string, error) {
	if !desktopReachable() {
		return nil, ErrUnsupported
	}
	home, _ := homeDir()
	var name string
	var args []string
	if p, ok := lookPath("zenity"); ok {
		name = p
		args = []string{"--file-selection", "--title=" + title, "--separator=\n"}
		switch kind {
		case pickFilesKind:
			args = append(args, "--multiple")
		case pickFoldersKind:
			args = append(args, "--directory", "--multiple")
		case pickDirectoryKind:
			args = append(args, "--directory")
		}
	} else if p, ok := lookPath("kdialog"); ok {
		name = p
		// kdialog takes the title as a separate argument: make sure it can never be
		// mistaken for an option.
		args = []string{"--title", strings.TrimLeft(title, "-")}
		switch kind {
		case pickFilesKind:
			args = append(args, "--getopenfilename", home, "--multiple", "--separate-output")
		default:
			args = append(args, "--getexistingdirectory", home)
		}
	} else {
		return nil, ErrUnsupported
	}
	out, err := run(name, args, runOpts{timeout: dialogTimeout, maxOut: maxPickerBytes, env: sessionEnv()})
	if err != nil {
		// Both tools exit with status 1 and print nothing when cancelled.
		if exitCodeOf(err) == 1 && len(bytes.TrimSpace(out)) == 0 {
			return nil, nil
		}
		return nil, err
	}
	var paths []string
	for _, line := range splitLines(out, false) {
		if filepath.IsAbs(line) {
			if _, err := os.Lstat(line); err == nil {
				paths = append(paths, line)
			}
		}
	}
	return paths, nil
}

func pickFiles() ([]string, error) {
	return runLinuxPicker(pickFilesKind, "Choose files to send with ChimeraLink")
}

func pickFolders() ([]string, error) {
	return runLinuxPicker(pickFoldersKind, "Choose folders to send with ChimeraLink")
}

func pickDirectory(title string) (string, error) {
	paths, err := runLinuxPicker(pickDirectoryKind, title)
	if err != nil || len(paths) == 0 {
		return "", err
	}
	return paths[0], nil
}

// keepAwake holds a systemd-inhibit lock whose inhibited command is `cat` reading a
// pipe owned by this process: closing the pipe (release, or this process dying for any
// reason) ends cat, which ends systemd-inhibit and drops the lock.
func keepAwake(on bool) {
	awake.set(on, func() (*exec.Cmd, io.Closer, error) {
		inhibit, ok := lookPath("systemd-inhibit")
		if !ok {
			return nil, nil, ErrUnsupported
		}
		cat, ok := lookPath("cat")
		if !ok {
			return nil, nil, ErrUnsupported
		}
		r, w, err := os.Pipe()
		if err != nil {
			return nil, nil, err
		}
		cmd := newCommand(inhibit, "--what=idle:sleep", "--who=ChimeraLink", "--why=Transferring files", "--mode=block", cat)
		cmd.Stdin = r
		err = cmd.Start()
		_ = r.Close() // the child holds its own copy
		if err != nil {
			_ = w.Close()
			return nil, nil, err
		}
		return cmd, w, nil
	})
}

func repairFirewall() error { return ErrUnsupported }

func networkWarnings() []string { return nil }

func attachConsole() {}
