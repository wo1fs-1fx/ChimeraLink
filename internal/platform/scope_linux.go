//go:build linux

package platform

import (
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
)

// GUI helpers that may outlive the request that started them — the program that opens
// a file or URL (xdg-open, gio open, and whatever application they launch), the browser
// showing the ChimeraLink window, and the process that owns the clipboard after a copy
// (wl-copy, xclip, xsel) — must not stay in the cgroup of a systemd unit that starts
// them. The background service's unit is stopped on every update, restart, `chimeralink
// quit` and crash, and systemd then kills everything left in its cgroup (the default
// KillMode=control-group): a LibreOffice the user opened from the window, with its
// unsaved documents, or the copied text. So when this process runs as a systemd unit
// (systemd sets INVOCATION_ID) these helpers are started as
//
//	systemd-run --user --scope --quiet --collect --description=ChimeraLink --expand-environment=no -- <helper> <args…>
//
// systemd-run moves itself into a new transient scope of the user's service manager
// and then executes the helper there, keeping its environment (the borrowed session
// variables) and working directory. The fixed description keeps file paths and launch
// URLs out of the journal (by default the command line is the scope's description, and
// the manager logs it), and --expand-environment=no keeps a '$' in a file name from ever
// being expanded. Short-lived helpers (notify-send, dbus-send, pickers, systemctl) are
// started directly, as before.
//
// Scopes are used only after a probe that runs once per process (per systemd-run):
// `systemd-run <options> -- true` with the options above, then without
// --expand-environment=no (systemd before 254 doesn't know it). If neither works (the
// manager refuses transient units, a stale socket, a systemd-run without --collect),
// helpers are started directly, and that is logged once.

// scopeOptionSets are the systemd-run options that precede "--", in order of
// preference.
var scopeOptionSets = [][]string{
	{"--user", "--scope", "--quiet", "--collect", "--description=ChimeraLink", "--expand-environment=no"},
	{"--user", "--scope", "--quiet", "--collect", "--description=ChimeraLink"},
}

// scopeProbe caches the outcome of the probe.
var scopeProbe struct {
	mu   sync.Mutex
	path string   // the systemd-run probed ("" = none yet)
	opts []string // the options that work (nil: scopes can't be used)
}

// logf reports platform problems that have no caller to return them to (a variable so
// tests can capture it).
var logf = log.Printf

// scopeOptions returns the systemd-run options to start a helper in a scope of its own
// with (probing systemdRun the first time), or nil when scopes don't work here.
func scopeOptions(systemdRun string) []string {
	p := &scopeProbe
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.path == systemdRun {
		return p.opts
	}
	p.path, p.opts = systemdRun, nil
	var why string
	for _, opts := range scopeOptionSets {
		args := append(slices.Clone(opts), "--", "true")
		_, err := run(systemdRun, args, runOpts{timeout: quickTimeout, env: sessionEnv(), dir: detachedDir()})
		if err == nil {
			p.opts = opts
			return opts
		}
		why = probeFailure(err)
	}
	logf("chimeralink: systemd-run --user --scope doesn't work here (%s); the programs ChimeraLink opens are started directly and end when ChimeraLink's systemd unit stops", why)
	return nil
}

// probeFailure describes why a probe failed: systemd-run's message when it printed one.
func probeFailure(err error) string {
	if msg := oneLine(stderrOf(err), 300); msg != "" {
		return msg
	}
	var ce *cmdError
	switch {
	case errors.As(err, &ce) && ce.timedOut:
		return "no answer in time"
	case errors.As(err, &ce):
		return ce.err.Error()
	}
	return err.Error()
}

// resetScopeProbe forgets the probe's outcome (tests).
func resetScopeProbe() {
	p := &scopeProbe
	p.mu.Lock()
	p.path, p.opts = "", nil
	p.mu.Unlock()
}

// inOwnScope returns the program and arguments that run name (an absolute path) with
// args in a transient scope of its own when this process is a systemd unit, systemd-run
// is installed and works (scopeOptions) and the user's service manager is reachable;
// otherwise name and args unchanged (the helper is started directly).
func inOwnScope(name string, args []string) (string, []string) {
	if os.Getenv("INVOCATION_ID") == "" {
		return name, args
	}
	systemdRun, ok := lookPath(scopeRunner)
	if !ok || !userManagerListening() {
		return name, args
	}
	opts := scopeOptions(systemdRun)
	if opts == nil {
		return name, args
	}
	argv := make([]string, 0, len(opts)+2+len(args))
	argv = append(append(append(append(argv, opts...), "--"), name), args...)
	return systemdRun, argv
}

// userManagerListening reports whether the user's service manager listens on
// $XDG_RUNTIME_DIR/systemd/private (XDG_RUNTIME_DIR as a GUI helper sees it), where
// systemd-run --user --scope connects. A unit of the system manager (no user manager)
// thus starts its helpers directly instead of failing.
func userManagerListening() bool {
	dir := sessionValue("XDG_RUNTIME_DIR")
	if !filepath.IsAbs(dir) {
		return false
	}
	fi, err := os.Stat(filepath.Join(dir, "systemd", "private"))
	return err == nil && fi.Mode()&os.ModeSocket != 0
}

// guiHelper returns the command that starts the long-lived GUI helper name (an
// absolute path) with args: in a scope of its own (inOwnScope), with the borrowed
// session environment (guiEnv), the home directory as working directory (detachedDir)
// and in a session of its own.
func guiHelper(name string, args ...string) *exec.Cmd {
	env := guiEnv()
	name, args = inOwnScope(name, args)
	cmd := newCommand(name, args...)
	cmd.Env = env
	setDir(cmd, detachedDir())
	detach(cmd)
	return cmd
}
