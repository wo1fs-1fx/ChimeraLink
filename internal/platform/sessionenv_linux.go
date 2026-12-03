//go:build linux

package platform

import (
	"cmp"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Graphical-session environment for GUI helpers started by a process that has none.
//
// On the always-on Linux setup (docs/SPEC.md §8) the core runs as a systemd --user
// service started at boot, before anybody logs in, so its own environment never
// contains WAYLAND_DISPLAY or DISPLAY — not even after the user logs in. GNOME
// publishes the session variables to the user's service manager at login, where
// `systemctl --user show-environment` reveals them. Helpers that need the desktop
// (xdg-open, the file manager's ShowItems, notify-send, wl-copy, the browser) get those
// variables added while that session is live, so "Show in Files", "Open", "Open link",
// "Copy" and notifications requested from the window also work when the core is the
// service. Nothing is borrowed when the Wayland socket or X display does not exist
// (nobody logged in, or a stale value left behind after logout).

// sessionEnvTTL bounds how long a looked-up session environment is reused.
const sessionEnvTTL = 5 * time.Second

// sessionVars are the variables copied from the user manager, in this order.
var sessionVars = []string{
	"WAYLAND_DISPLAY", "DISPLAY", "XAUTHORITY", "XDG_SESSION_TYPE",
	"XDG_CURRENT_DESKTOP", "XDG_SESSION_DESKTOP", "DESKTOP_SESSION",
	"DBUS_SESSION_BUS_ADDRESS", "XDG_RUNTIME_DIR",
}

// x11SocketDir holds the local X server sockets (a variable so tests can move it).
var x11SocketDir = "/tmp/.X11-unix"

// managerEnvironment returns `systemctl --user show-environment` output (a variable so
// tests can fake the user manager).
var managerEnvironment = func() ([]byte, error) {
	return systemctlUser(managerProbeTimeout, "show-environment")
}

var sessionEnvCache struct {
	mu  sync.Mutex
	at  time.Time
	env []string
}

// sessionEnv returns KEY=VALUE entries to add to a GUI helper's environment: nil when
// this process has a display of its own (nothing to add), else the live session's
// variables from the user manager (cached for sessionEnvTTL), or nil when no session
// is live.
func sessionEnv() []string {
	if hasDisplay() {
		return nil
	}
	c := &sessionEnvCache
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.at.IsZero() && time.Since(c.at) < sessionEnvTTL {
		return c.env
	}
	c.env, c.at = nil, time.Now()
	if out, err := managerEnvironment(); err == nil {
		c.env = liveSessionEnv(parseEnvironment(out), os.Getenv)
	}
	return c.env
}

// resetSessionEnv forgets the cached session environment (tests).
func resetSessionEnv() {
	c := &sessionEnvCache
	c.mu.Lock()
	c.at, c.env = time.Time{}, nil
	c.mu.Unlock()
}

// guiEnv returns the environment for a GUI helper started with exec.Cmd: nil (inherit
// ours unchanged) when nothing needs adding, else os.Environ() plus sessionEnv().
func guiEnv() []string {
	extra := sessionEnv()
	if len(extra) == 0 {
		return nil
	}
	return append(os.Environ(), extra...)
}

// sessionValue returns the value a GUI helper will see for key: ours if set, else the
// borrowed session value, else "".
func sessionValue(key string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	for _, kv := range sessionEnv() {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v
		}
	}
	return ""
}

// parseEnvironment parses `systemctl show-environment` output (KEY=VALUE lines).
// Values that systemd had to quote ($'…') are skipped: the session variables never
// contain characters that need it.
func parseEnvironment(out []byte) map[string]string {
	vars := make(map[string]string)
	for _, line := range strings.Split(string(out), "\n") {
		k, v, ok := strings.Cut(strings.TrimRight(line, "\r"), "=")
		if !ok || k == "" || strings.HasPrefix(v, "$'") || strings.ContainsAny(k, " \t") {
			continue
		}
		vars[k] = v
	}
	return vars
}

// liveSessionEnv returns the session variables from vars as KEY=VALUE entries when they
// describe a live session (the Wayland socket or the local X display exists), leaving
// out every variable this process already has (getenv). Otherwise it returns nil.
func liveSessionEnv(vars map[string]string, getenv func(string) string) []string {
	runtimeDir := cmp.Or(getenv("XDG_RUNTIME_DIR"), vars["XDG_RUNTIME_DIR"])
	if !waylandLive(vars["WAYLAND_DISPLAY"], runtimeDir) && !x11Live(vars["DISPLAY"]) {
		return nil
	}
	var env []string
	for _, k := range sessionVars {
		if v := vars[k]; v != "" && getenv(k) == "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// waylandLive reports whether the Wayland display socket exists (WAYLAND_DISPLAY is a
// socket name relative to XDG_RUNTIME_DIR, or an absolute path).
func waylandLive(display, runtimeDir string) bool {
	if display == "" || strings.ContainsRune(display, 0) {
		return false
	}
	p := display
	if !filepath.IsAbs(p) {
		if runtimeDir == "" || strings.Contains(display, "/") {
			return false
		}
		p = filepath.Join(runtimeDir, display)
	}
	fi, err := os.Stat(p)
	return err == nil && fi.Mode()&os.ModeSocket != 0
}

// x11Live reports whether DISPLAY names a local X server (":N" or ":N.S") whose socket
// exists. Remote displays are not borrowed.
func x11Live(display string) bool {
	n, ok := strings.CutPrefix(display, ":")
	if !ok {
		return false
	}
	if i := strings.IndexByte(n, '.'); i >= 0 {
		n = n[:i]
	}
	if n == "" || strings.Trim(n, "0123456789") != "" {
		return false
	}
	fi, err := os.Stat(filepath.Join(x11SocketDir, "X"+n))
	return err == nil && fi.Mode()&os.ModeSocket != 0
}
