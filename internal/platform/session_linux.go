//go:build linux

package platform

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Linux side of docs/SPEC.md §8: notifications with buttons (notify-send), the desktop
// session check and the systemd user service.

// Timeouts of the systemd / logind helpers.
const (
	serviceQueryTimeout  = 5 * time.Second  // systemctl --user is-active
	managerProbeTimeout  = 3 * time.Second  // systemctl --user show-environment
	serviceActionTimeout = installTimeout   // daemon-reload, enable, start, stop, …
	socketStopTimeout    = 10 * time.Second // StopUISocket: a quit waits for it
	lingerTimeout        = 10 * time.Second // loginctl enable-linger
	// notifyWaitTimeout bounds a waiting notify-send in case the caller's context never
	// ends; reaching it counts as an expired notification.
	notifyWaitTimeout = dialogTimeout
)

// Well-known system locations, variables so tests can point them elsewhere.
var (
	systemdRunDir      = "/run/systemd/system"         // exists when systemd is the init system
	lingerDir          = "/var/lib/systemd/linger"     // one empty file per lingering user
	runUserDir         = "/run/user"                   // per-user runtime directories
	waylandSessionsDir = "/usr/share/wayland-sessions" // Wayland desktop sessions installed
	xSessionsDir       = "/usr/share/xsessions"        // X11 desktop sessions installed
)

func hasDesktopSession() bool { return hasDisplay() }

// desktopReachable: our own display, or a live session borrowed from the user manager
// (sessionenv_linux.go) when this process is the background service.
func desktopReachable() bool { return hasDisplay() || len(sessionEnv()) > 0 }

// notifyIcon returns the --icon value for notify-send: the installed icon file when it
// exists, else the icon name "chimeralink" (resolved through the icon theme).
func notifyIcon() string {
	if icon := installedIconPath(); icon != "" && fileExists(icon) {
		return icon
	}
	return "chimeralink"
}

// notifySendCaps caches, per notify-send binary, whether it supports --action/--wait.
var notifySendCaps struct {
	mu      sync.Mutex
	path    string
	actions bool
}

// notifySendSupportsActions runs `notify-send --help` once per binary path and reports
// whether it advertises --action and --wait. A timed-out check is not cached.
func notifySendSupportsActions(path string) bool {
	c := &notifySendCaps
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.path == path {
		return c.actions
	}
	out, err := run(path, []string{"--help"}, runOpts{timeout: quickTimeout})
	var ce *cmdError
	if errors.As(err, &ce) && ce.timedOut {
		return false
	}
	c.path, c.actions = path, notifySendHasActions(out)
	return c.actions
}

// notifyWithActions implements NotifyWithActions; n is already sanitised.
func notifyWithActions(ctx context.Context, n Notification, actions []Action) (string, error) {
	p, ok := lookPath("notify-send")
	if !ok || !notifySendSupportsActions(p) {
		_ = notify(n)
		return "", ErrUnsupported
	}
	acts := cleanActions(actions)
	out, err := run(p, notifySendActionArgs(notifyIcon(), n, acts), runOpts{
		ctx:       ctx,
		interrupt: true, // SIGINT: notify-send closes the notification before exiting
		timeout:   notifyWaitTimeout,
		maxOut:    64 << 10,
		env:       sessionEnv(),
	})
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if key := parseNotifyAction(out, acts); key != "" {
		return key, nil
	}
	if err != nil {
		var ce *cmdError
		if errors.As(err, &ce) && ce.timedOut {
			return "", nil // our safety limit: same as an expired notification
		}
		// Either nothing could be shown, or the server showed it without buttons (it
		// lacks the "actions" capability): a plain Notify would not do better.
		return "", fmt.Errorf("notification with buttons not shown (%v): %w", err, ErrUnsupported)
	}
	return "", nil // dismissed, expired or closed
}

// ---------------------------------------------------------------------------------
// systemd user service.

// errNoSystemctl is returned when systemctl is not installed.
var errNoSystemctl = fmt.Errorf("systemctl is not installed: %w", ErrUnsupported)

// systemctlUser runs `systemctl --user args…` and returns its stdout.
func systemctlUser(timeout time.Duration, args ...string) ([]byte, error) {
	p, ok := lookPath("systemctl")
	if !ok {
		return nil, errNoSystemctl
	}
	return run(p, append([]string{"--user"}, args...), runOpts{timeout: timeout, env: userBusEnv()})
}

// userBusEnv returns XDG_RUNTIME_DIR=/run/user/<uid> when the variable is unset (su,
// cron, some SSH setups) but that directory exists, so that systemctl --user can still
// reach the user's service manager.
func userBusEnv() []string {
	if os.Getenv("XDG_RUNTIME_DIR") != "" {
		return nil
	}
	if dir := filepath.Join(runUserDir, strconv.Itoa(os.Getuid())); dirExists(dir) {
		return []string{"XDG_RUNTIME_DIR=" + dir}
	}
	return nil
}

// systemctlError describes a failed `systemctl --user what`, including systemctl's
// trimmed error output.
func systemctlError(err error, what string) error {
	if err == nil || errors.Is(err, ErrUnsupported) {
		return err
	}
	if msg := oneLine(stderrOf(err), 400); msg != "" {
		return fmt.Errorf("systemctl --user %s failed: %s", what, msg)
	}
	return fmt.Errorf("systemctl --user %s: %w", what, err)
}

// userManagerReachable reports whether systemctl --user can talk to the user's service
// manager.
func userManagerReachable() bool {
	_, err := systemctlUser(managerProbeTimeout, "show-environment")
	return err == nil
}

func defaultInstallOptions() InstallOptions {
	return InstallOptions{
		Service:   userManagerReachable() || dirExists(systemdRunDir),
		Autostart: true,
	}
}

func serviceInstalled() bool {
	lp, err := linuxLocations()
	return err == nil && fileExists(lp.unit)
}

// socketInstalled reports whether the chimeralink.socket user unit file exists.
func socketInstalled() bool {
	lp, err := linuxLocations()
	return err == nil && fileExists(lp.socket)
}

func serviceActive() bool { return unitActive(serviceUnitName) }

// unitActive reports whether `systemctl --user is-active unit` says the unit is active,
// activating or reloading (a socket unit is "active" while it listens and while its
// service runs).
func unitActive(unit string) bool {
	out, err := systemctlUser(serviceQueryTimeout, "is-active", unit)
	if err != nil && exitCodeOf(err) < 0 {
		return false // systemctl missing, timed out or killed
	}
	// is-active prints the state also when it exits non-zero (e.g. 3 for "activating").
	return parseServiceActive(out)
}

// startService starts or restarts chimeralink.service. Its Wants=/After=chimeralink.socket
// make systemd start a socket that isn't listening first (also for a restart, after
// the service has stopped), and leave a listening one alone.
func startService(restart bool) error {
	verb := "start"
	if restart {
		verb = "restart"
	}
	_, err := systemctlUser(serviceActionTimeout, verb, serviceUnitName)
	return systemctlError(err, verb+" "+serviceUnitName)
}

// stopService stops the socket and the service in one systemctl call. The socket is
// named first: systemctl queues one stop job per unit, one after the other, and with
// the socket first no connection can start the service again in between. Jobs queued
// at the same time still stop the service first (it is After= the socket).
func stopService() error {
	units := []string{serviceUnitName}
	if socketInstalled() {
		units = []string{socketUnitName, serviceUnitName}
	}
	_, err := systemctlUser(serviceActionTimeout, append([]string{"stop"}, units...)...)
	return systemctlError(err, "stop "+strings.Join(units, " "))
}

// errNoSocketUnit is StopUISocket's answer when chimeralink.socket isn't installed.
var errNoSocketUnit = fmt.Errorf("%s is not installed: %w", socketUnitName, ErrUnsupported)

// stopUISocket stops chimeralink.socket only. A service that runs keeps running (systemd
// doesn't stop a socket's service with it) and keeps its own copy of the listening
// socket until it exits.
func stopUISocket() error {
	if !socketInstalled() {
		return errNoSocketUnit
	}
	_, err := systemctlUser(socketStopTimeout, "stop", socketUnitName)
	return systemctlError(err, "stop "+socketUnitName)
}

// unitHome returns $HOME when %h in the user's units means the same directory (the
// account's home directory, or $HOME when the account cannot be looked up), else "".
func unitHome() string {
	home, err := homeDir()
	if err != nil {
		return ""
	}
	if u, err := user.Current(); err == nil && u.HomeDir != "" && !samePath(u.HomeDir, home) {
		return ""
	}
	return home
}

// ---------------------------------------------------------------------------------
// Lingering (the user's service manager runs without a login session).

// accountName returns the user name of this process ("" when unknown).
func accountName() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return os.Getenv("USER")
}

// lingerEnabled reports whether lingering is on for name: `loginctl show-user`, else
// the /var/lib/systemd/linger/<name> flag file.
func lingerEnabled(name string) bool {
	if p, ok := lookPath("loginctl"); ok {
		who := name
		if who == "" {
			who = strconv.Itoa(os.Getuid())
		}
		out, err := run(p, []string{"show-user", who, "--property=Linger", "--value"}, runOpts{timeout: quickTimeout})
		if err == nil {
			if on, ok := parseLinger(out); ok {
				return on
			}
		}
	}
	if name == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(lingerDir, name))
	return err == nil
}

// ensureLinger turns lingering on if needed (loginctl enable-linger works without a
// password for the user of an active local session) and reports the outcome in res.
func ensureLinger(res *InstallResult) {
	name := accountName()
	if lingerEnabled(name) {
		res.Installed = append(res.Installed, "Lingering is on: the ChimeraLink service keeps running when nobody is logged in")
		return
	}
	if p, ok := lookPath("loginctl"); ok {
		if _, err := run(p, []string{"--no-ask-password", "enable-linger"}, runOpts{timeout: lingerTimeout}); err == nil {
			res.Installed = append(res.Installed, "Lingering turned on (loginctl enable-linger): the ChimeraLink service keeps running when nobody is logged in")
			return
		}
	}
	res.Notes = append(res.Notes, lingerNote(name))
}

// ---------------------------------------------------------------------------------
// Helper programs used by the desktop companion.

// desktopDependencyNotes lists missing helper programs that matter on this machine:
// wl-copy when it has Wayland (a Wayland session now, or Wayland sessions installed),
// and the notification, browser and file-picker helpers when it has a desktop at all.
func desktopDependencyNotes() []string {
	wayland := os.Getenv("WAYLAND_DISPLAY") != "" || dirExists(waylandSessionsDir)
	desktop := wayland || hasDisplay() || dirExists(xSessionsDir)
	return dependencyNotes(desktop, wayland)
}

// dependencyNotes returns one note per missing program (looked up in $PATH).
func dependencyNotes(desktop, wayland bool) []string {
	var notes []string
	if wayland {
		if _, ok := lookPath("wl-copy"); !ok {
			notes = append(notes, "Install wl-clipboard (sudo apt install wl-clipboard) so received text can be copied to the clipboard.")
		}
	}
	if !desktop {
		return notes
	}
	if _, ok := lookPath("notify-send"); !ok {
		notes = append(notes, "Install libnotify-bin (sudo apt install libnotify-bin) to get notifications with Accept and Decline buttons.")
	}
	if _, ok := lookPath(chromiumBrowsers...); !ok {
		notes = append(notes, "Google Chrome or Chromium is not installed, so the ChimeraLink window opens in a normal browser tab.")
	}
	if _, ok := lookPath("zenity", "kdialog"); !ok {
		notes = append(notes, "Install zenity (sudo apt install zenity) so “Send Files…” in the tray menu can show a file picker; without it, it opens the ChimeraLink window.")
	}
	return notes
}
