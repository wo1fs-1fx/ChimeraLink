package app

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"chimeralink/internal/config"
	"chimeralink/internal/platform"
)

// relaunchDelay gives the first-run response time to reach the UI before this
// instance exits in favour of the installed copy.
const relaunchDelay = 500 * time.Millisecond

// firstRunRequest is the body of POST /api/local/first-run.
type firstRunRequest struct {
	DeviceName    string `json:"device_name"`
	LaunchAtLogin bool   `json:"launch_at_login"`
	Integrations  bool   `json:"integrations"`
	SelfInstall   bool   `json:"self_install"`
}

// firstRunResponse answers POST /api/local/first-run. Notes (in addition to the
// spec's "relaunching") lists problems that did not stop the setup.
type firstRunResponse struct {
	Relaunching bool     `json:"relaunching"`
	Notes       []string `json:"notes"`
}

func (a *App) handleFirstRun(w http.ResponseWriter, r *http.Request) {
	var req firstRunRequest
	if err := decodeJSON(w, r, &req, false); err != nil {
		writeErr(w, err)
		return
	}
	resp, err := a.completeFirstRun(req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// completeFirstRun applies the first-run choices: self-install (Windows/Linux, when
// not installed yet), device name, right-click integrations, launch at login (not in
// macOS shell mode, where the shell owns it), and marks setup done. After a
// self-install that moved the executable it starts the installed copy with
// --background and quits shortly after; otherwise deferred networking starts now.
func (a *App) completeFirstRun(req firstRunRequest) (firstRunResponse, error) {
	a.firstRunMu.Lock()
	defer a.firstRunMu.Unlock()

	resp := firstRunResponse{Notes: []string{}}
	name := ""
	if strings.TrimSpace(req.DeviceName) != "" {
		n, err := config.CleanDeviceName(req.DeviceName)
		if err != nil {
			return resp, newError(http.StatusBadRequest, "%s", capitalize(err.Error()))
		}
		if err := checkOwnName(n); err != nil {
			return resp, err
		}
		name = n
	}

	a.mu.Lock()
	canInstall := a.canSelfInstall
	a.mu.Unlock()
	relaunch, installed := "", false
	if req.SelfInstall && canInstall {
		// The recommended setup (on Linux also the background service, SPEC §8.1),
		// with the login item only when the user asked for it.
		opts := a.sys.installOptions()
		opts.Autostart = req.LaunchAtLogin
		res, err := a.sys.selfInstallWith(opts)
		if err != nil {
			return resp, osError(err, "install ChimeraLink")
		}
		installed, relaunch = true, res.Relaunch
		resp.Notes = append(resp.Notes, res.Notes...)
	}
	if req.Integrations && !installed { // SelfInstall already set up the integrations
		resp.Notes = append(resp.Notes, a.installIntegrationNotes()...)
	}
	login, note := a.applyFirstRunLogin(req.LaunchAtLogin, relaunch != "")
	if note != "" {
		resp.Notes = append(resp.Notes, note)
	}

	_, err := a.store.Update(func(s *config.Settings) {
		if name != "" {
			s.DeviceName = name
		}
		if !a.shellOwnsLoginItem() { // the macOS shell manages (and reports) its login item
			s.LaunchAtLogin = login
		}
		s.FirstRunDone = true
	})
	if err != nil {
		return resp, storeError(err)
	}

	if relaunch != "" {
		if a.relaunchFrom(relaunch) {
			resp.Relaunching = true
			return resp, nil
		}
		resp.Notes = append(resp.Notes, "ChimeraLink was installed but couldn't restart from its new location. Start it again from the Start menu or your app launcher.")
	}
	a.finishSetup()
	return resp, nil
}

// installIntegrationNotes installs the right-click integrations; failures become
// notes for the user.
func (a *App) installIntegrationNotes() []string {
	res, err := a.sys.installIntegrations()
	switch {
	case errors.Is(err, platform.ErrUnsupported):
		return []string{"The right-click menu integration isn't available on this computer."}
	case err != nil:
		a.logf("installing integrations: %v", err)
		return []string{fmt.Sprintf("Couldn't add ChimeraLink to the right-click menu: %v", err)}
	}
	return res.Notes
}

// applyFirstRunLogin makes the OS login item match the first-run choice and returns
// the value to store. The OS state is the truth, not the stored flag (`chimeralink
// install` may have added the login item already). When relaunching from the install
// location a wanted login item is left to the new instance (see
// reconcileLaunchAtLogin) so it points at the installed executable; an unwanted one is
// removed now, whichever executable it starts: the install may have kept an existing
// login item and pointed it at the installed copy, and launchAtLogin only recognises
// this executable's item. In macOS shell mode the shell owns the login item and
// nothing is done here.
func (a *App) applyFirstRunLogin(want, relaunching bool) (bool, string) {
	if a.shellOwnsLoginItem() {
		return want, ""
	}
	switch {
	case want && relaunching:
		return want, ""
	case !want && relaunching:
		// Remove it whatever launchAtLogin says (see above).
	case want == a.sys.launchAtLogin():
		return want, ""
	}
	err := a.sys.setLaunchAtLogin(want)
	switch {
	case err == nil:
		return want, ""
	case !want && errors.Is(err, platform.ErrUnsupported):
		return false, "" // no login items here, so there is none to remove
	case errors.Is(err, platform.ErrUnsupported):
		return false, "Opening ChimeraLink at login isn't supported on this computer."
	default:
		a.logf("setting launch at login: %v", err)
		if !want {
			return a.sys.launchAtLogin(), fmt.Sprintf("Couldn't stop ChimeraLink from opening at login: %v", err)
		}
		return false, fmt.Sprintf("Couldn't set ChimeraLink to open at login: %v", err)
	}
}

// relaunchFrom starts the installed executable and schedules this instance's exit.
// runtime.json is removed first so the new instance does not hand off to us; the
// UI port is released when we exit and the new instance retries it (relaunchEnv).
// The next core — the relaunched copy, or on Linux the background service — waits for
// our core lock, which shutdown releases last, and then binds the same UI port with
// the same token, so the open window reconnects. (On Linux the self-install enables
// the service and its socket but starts neither while this core holds the UI port;
// the relaunched companion starts the service, and systemd starts chimeralink.socket
// first.) On
// Linux the relaunched "--background" process is the desktop companion; it waits for
// this process's desktop lock (it sees relaunchEnv). A config directory other than
// the default one is passed on (--config-dir), so the new instance uses the same
// settings, identity and token.
func (a *App) relaunchFrom(exe string) bool {
	a.removeRuntime()
	_ = os.Setenv(relaunchEnv, "1")
	err := a.sys.startDetached(exe, a.relaunchArgs())
	_ = os.Unsetenv(relaunchEnv)
	if err != nil {
		a.logf("starting the installed copy %s: %v", exe, err)
		a.writeRuntime()
		return false
	}
	a.logf("started the installed copy %s; exiting", exe)
	time.AfterFunc(relaunchDelay, a.requestQuit)
	return true
}

// relaunchArgs are the arguments of the installed copy that relaunchFrom starts:
// "--background", plus "--config-dir <dir>" unless this core uses the config
// directory that a ChimeraLink started without one uses ($CHIMERALINK_HOME, which the new
// process inherits, or the system location).
func (a *App) relaunchArgs() []string {
	args := []string{"--background"}
	if a.sys.configDir != nil {
		if d, err := a.sys.configDir(); err == nil && d != "" && filepath.Clean(d) == a.dir {
			return args
		}
	}
	return append(args, "--config-dir", a.dir)
}

// finishSetup starts deferred networking and refreshes the UI's environment.
func (a *App) finishSetup() {
	a.computeInstallState()
	a.mu.Lock()
	setup := a.setupMode
	a.setupMode = false
	a.mu.Unlock()
	if setup {
		if err := a.startNetworking(); err != nil {
			a.logf("starting networking after setup: %v", err)
			a.mu.Lock()
			a.discWarning = "ChimeraLink couldn't start networking: " + err.Error()
			a.mu.Unlock()
		} else {
			a.writeRuntime()
		}
	}
	a.markDirty(dirtyEnv | dirtySelf | dirtySettings)
}
