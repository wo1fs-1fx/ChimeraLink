package platform

import "context"

// This file holds the API added for the Linux always-on design (docs/SPEC.md §8):
// a systemd --user background service running the core, plus a desktop companion
// (tray, notifications with actions, app window) inside the graphical session.
//
// The exported API below is frozen. The implementations live in session_linux.go
// (Linux), session_other.go (every other OS) and, for SelfInstallWith, in
// install_linux.go, install_windows.go, platform_darwin.go and platform_other.go.

// Action is a button on a notification shown with NotifyWithActions.
type Action struct {
	Key   string // returned when the button is chosen; "default" is reserved for a click on the notification body
	Label string // button text
}

// NotifyWithActions shows a notification with buttons and blocks until the user picks
// one (returns its Key; "default" when the body is clicked), the notification is
// dismissed or expires (returns "", nil), or ctx ends (returns "", ctx.Err()).
// Linux: notify-send --app-name=ChimeraLink --icon=<installed icon path or "chimeralink">
// --action=KEY=LABEL … --wait (libnotify ≥ 0.7.10 prints the chosen key on stdout);
// if notify-send is missing or too old it falls back to Notify and returns
// ("", ErrUnsupported). Title/body are sanitised like Notify. Other OSes:
// ("", ErrUnsupported) without showing anything.
//
// Details (Linux): support is detected once per notify-send binary from its --help
// output. Keys must be 1–64 characters out of [A-Za-z0-9._-] and unique; other actions
// are skipped, as are actions with an empty label except "default" (body click), which
// servers do not draw as a button and which is passed only when the caller includes it.
// The notification uses --urgency=normal. GNOME Shell keeps it in the message list after
// the banner hides, so the call may block until the user acts there: callers should
// pass a ctx that ends when the answer no longer matters. When ctx ends, notify-send
// gets SIGINT (libnotify ≥ 0.8 then closes the notification) and is killed 2 s later.
// If notify-send runs but fails (no notification server, or a server without buttons,
// which shows the notification without them), the error wraps ErrUnsupported and Notify
// is not called again.
func NotifyWithActions(ctx context.Context, n Notification, actions []Action) (key string, err error) {
	defer recoverErr(&err)
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return notifyWithActions(ctx, sanitizeNotification(n), actions)
}

// HasDesktopSession reports whether this process can reach a graphical session, i.e.
// whether opening windows, the tray, notifications and the clipboard can work.
// Linux: $WAYLAND_DISPLAY or $DISPLAY is set. macOS and Windows: true.
func HasDesktopSession() (ok bool) {
	defer recoverValue(&ok, false)
	return hasDesktopSession()
}

// DesktopReachable reports whether GUI helpers started by this process can reach a
// live graphical session: HasDesktopSession(), or on Linux a live session that the
// desktop published to the user's service manager. The latter is how the boot-time
// background service (which has no display of its own) opens files, reveals them, shows
// notifications and fills the clipboard while someone is logged in; nothing is borrowed
// when the session's Wayland socket / X display does not exist. macOS and Windows: true.
func DesktopReachable() (ok bool) {
	defer recoverValue(&ok, false)
	return desktopReachable()
}

// InstallOptions controls SelfInstallWith.
type InstallOptions struct {
	// Service (Linux): write ~/.config/systemd/user/chimeralink.service running
	// "<installed exe> serve --headless" (Restart=on-failure, WantedBy=default.target,
	// Wants=/After=chimeralink.socket) and chimeralink.socket, which listens on
	// 127.0.0.1:<UI port> for it (socket activation; the port is config.json's ui_port
	// in ConfigDir() when that is 1–65535, else protocol.DefaultUIPort; the file is only
	// read), then daemon-reload, enable both and (re)start them, and check linger so it
	// runs with nobody logged in. The socket is (re)started only when its file is new or
	// changed, before the service is (re)started; otherwise it keeps listening, so an
	// update never frees the port. Ignored on other OSes.
	//
	// Details (Linux): a running service is restarted, a stopped one started. When the
	// service runs but the socket doesn't (an install from before the socket: the
	// service bound the port itself), the socket isn't started on its own: restarting
	// the service stops it, then starts the socket and then the service again (one
	// systemd transaction, Wants=/After=). When the installing process itself listens on
	// the UI port (a first-run self-install inside a ChimeraLink core) and the service isn't
	// running, neither is started: the socket couldn't bind yet. Both are enabled, and
	// the next StartService (the relaunched desktop companion starts an installed,
	// stopped service) or the next start of the user's service manager starts them.
	Service bool
	// Autostart registers the desktop companion ("<installed exe> --background") to
	// start at login (Linux XDG autostart ~/.config/autostart/chimeralink.desktop, Windows
	// Run key value "ChimeraLink"). When false, an existing ChimeraLink login item is removed,
	// whatever executable it starts (from an earlier install, or added by hand) — the
	// same as SetLaunchAtLogin(false); InstallResult.LoginItem tells whether one is left.
	Autostart bool
}

// DefaultInstallOptions returns the recommended options: Linux {Service: a systemd
// user manager is available, Autostart: true}; Windows {Autostart: true}; macOS zero.
//
// On Linux "available" means `systemctl --user show-environment` succeeds within 3 s,
// or systemd is the init system (/run/systemd/system exists).
func DefaultInstallOptions() (opts InstallOptions) {
	defer recoverValue(&opts, InstallOptions{})
	return defaultInstallOptions()
}

// SelfInstallWith is SelfInstall with explicit options. SelfInstall() is equivalent to
// SelfInstallWith(DefaultInstallOptions()). macOS: ErrUnsupported.
//
// Linux: the executable is copied to ~/.local/bin/chimeralink through a temporary file and
// a rename (a running copy keeps working), followed by the launcher, icon, chimeralink://
// handler and right-click integrations, then opts. Problems that do not prevent using
// ChimeraLink (systemd unreachable, linger off, missing helper programs, …) become Notes;
// the Installed and Notes slices of the result are never nil.
func SelfInstallWith(opts InstallOptions) (res InstallResult, err error) {
	defer recoverErr(&err)
	installMu.Lock()
	defer installMu.Unlock()
	res, err = selfInstallWith(opts)
	return normalizeResult(res), err
}

// ServiceInstalled reports whether the ChimeraLink background service is installed
// (Linux: the chimeralink.service user unit file exists; an install from before
// chimeralink.socket counts too). Other OSes: false.
func ServiceInstalled() (installed bool) {
	defer recoverValue(&installed, false)
	return serviceInstalled()
}

// ServiceActive reports whether the background service is running or starting
// (Linux: `systemctl --user is-active chimeralink.service` is "active", "activating" or
// "reloading"). Other OSes: false.
//
// Only the service counts, not chimeralink.socket: while just the socket listens, no core
// runs (the next connection to the UI port would start one, but FindRunning doesn't
// connect without the core lock), so ServiceActive is false and a caller that needs
// the core starts it with StartService. A service that the socket is starting is
// "activating", i.e. active.
func ServiceActive() (active bool) {
	defer recoverValue(&active, false)
	return serviceActive()
}

// StartService starts the background service, or restarts it when restart is true
// (Linux: systemctl --user start|restart chimeralink.service). Other OSes: ErrUnsupported.
//
// On Linux the service's Wants=/After=chimeralink.socket start the socket first when it
// isn't listening (after StopService or a quit that called StopUISocket), so the
// service takes the UI port over from it. A restart leaves a listening socket alone:
// the port stays bound while the service restarts and connections wait. A missing
// systemctl yields an error wrapping ErrUnsupported; a failure carries systemctl's
// (trimmed) error output.
func StartService(restart bool) (err error) {
	defer recoverErr(&err)
	return startService(restart)
}

// StopService stops the background service if it runs, and its socket unit (Linux:
// systemctl --user stop chimeralink.socket chimeralink.service; only chimeralink.service when no
// socket unit is installed), so a connection to the UI port can't start the service
// again. Both stay enabled: StartService (or the next start of the user's service
// manager) starts them again. Other OSes: ErrUnsupported.
func StopService() (err error) {
	defer recoverErr(&err)
	return stopService()
}

// StopUISocket stops the systemd socket unit that holds ChimeraLink's window/command port
// while the service restarts (Linux: systemctl --user stop chimeralink.socket), so a
// deliberate quit doesn't start the service again on the next connection. Other OSes,
// or no socket unit installed: an error wrapping ErrUnsupported (docs/SPEC.md §8.1).
//
// The core calls it while it runs as the service with the socket's listening socket,
// right before it quits on request: the service keeps its copy of the listening socket
// (and keeps running) until it exits, then the port is free. The socket starts again
// with the service (StartService) or the next start of the user's service manager. A
// crash or `systemctl --user restart chimeralink` doesn't call it, so the socket keeps the
// port. On Linux a missing systemctl yields an error wrapping ErrUnsupported; a
// failure carries systemctl's (trimmed) error output.
func StopUISocket() (err error) {
	defer recoverErr(&err)
	return stopUISocket()
}
