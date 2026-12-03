//go:build linux

package platform

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Tests of the Linux session API (docs/SPEC.md §8). They never reach a real systemd,
// logind or notification server: $PATH is always replaced by a directory of fake
// programs (shell scripts using only builtins and absolute paths), HOME/XDG point at
// temporary directories, and the system locations are redirected (isolateSystem).

// isolateSystem points the well-known system paths at missing temporary locations.
func isolateSystem(t *testing.T) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "system")
	for p, v := range map[*string]string{
		&systemdRunDir:      filepath.Join(root, "run", "systemd", "system"),
		&lingerDir:          filepath.Join(root, "var", "lib", "systemd", "linger"),
		&runUserDir:         filepath.Join(root, "run", "user"),
		&waylandSessionsDir: filepath.Join(root, "usr", "share", "wayland-sessions"),
		&xSessionsDir:       filepath.Join(root, "usr", "share", "xsessions"),
	} {
		old := *p
		*p = v
		t.Cleanup(func() { *p = old })
	}
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("INVOCATION_ID", "") // not a systemd unit: GUI helpers start directly
}

// fakeTools writes the given fake programs into a new directory, makes that directory
// the whole $PATH and returns a state directory exported as $CHIMERALINK_FAKE_DIR.
func fakeTools(t *testing.T, programs map[string]string) (state string) {
	t.Helper()
	bin := t.TempDir()
	for name, body := range programs {
		if err := writeFileAtomic(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	state = t.TempDir()
	t.Setenv("CHIMERALINK_FAKE_DIR", state)
	return state
}

// touch creates the (empty) flag file name in dir.
func touch(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// readLog returns the lines of a fake program's log ("" lines dropped) and empties it.
func readLog(t *testing.T, p string) []string {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	_ = os.Remove(p)
	return splitLines(data, false)
}

// readArgs returns the arguments recorded by a fake as <prefix>argc and <prefix>argN.
func readArgs(t *testing.T, prefix string) []string {
	t.Helper()
	data, err := os.ReadFile(prefix + "argc")
	if err != nil {
		t.Fatalf("fake did not run: %v", err)
	}
	n, _ := strconv.Atoi(string(data))
	args := make([]string, n)
	for i := range args {
		b, err := os.ReadFile(prefix + "arg" + strconv.Itoa(i+1))
		if err != nil {
			t.Fatal(err)
		}
		args[i] = string(b)
	}
	return args
}

// recordArgs is shell code storing "$@" as files "${rec}argc", "${rec}arg1", … (rec
// ends with "."; readArgs reads them back).
const recordArgs = `i=0
for a do
	i=$((i + 1))
	printf '%s' "$a" > "${rec}arg$i"
done
printf '%s' "$i" > "${rec}argc"
`

// fakeNotifySend imitates libnotify's notify-send. Flag files in $CHIMERALINK_FAKE_DIR:
// old (no --action/--wait in --help), fail, block (wait for SIGINT), ignore-int, key
// (the line to print). Each call is recorded as call<N>.argc / call<N>.arg<i>.
const fakeNotifySend = `#!/bin/sh
d=$CHIMERALINK_FAKE_DIR
if [ "$1" = --help ]; then
	printf 'x\n' >> "$d/help.log"
	if [ -e "$d/old" ]; then
		printf 'Usage:\n  notify-send [OPTION...] <SUMMARY> [BODY] - create a notification\n  -u, --urgency=LEVEL\n  -i, --icon=ICON\n'
	else
		printf 'Usage:\n  notify-send [OPTION…] <SUMMARY> [BODY] - create a notification\n  -w, --wait   Wait for the notification to be closed before exiting.\n  -A, --action=[NAME=]Text...   Specifies the actions to display to the user.\n'
	fi
	exit 0
fi
n=0
while [ -e "$d/call$n.argc" ]; do n=$((n + 1)); done
rec=$d/call$n.
` + recordArgs + `if [ -e "$d/fail" ]; then
	echo "Failed to show notification: GDBus.Error:org.freedesktop.DBus.Error.ServiceUnknown: The name org.freedesktop.Notifications was not provided by any .service files" >&2
	exit 1
fi
if [ -e "$d/block" ]; then
	trap 'kill "$pid" 2>/dev/null; printf interrupted > "$d/interrupted"; exit 0' INT
	/bin/sleep 20 >/dev/null 2>&1 &
	pid=$!
	printf '%s' "$pid" > "$d/sleep.pid"
	: > "$d/started"
	wait "$pid"
	exit 0
fi
if [ -e "$d/ignore-int" ]; then
	trap '' INT
	: > "$d/started"
	exec /bin/sleep 20
fi
if [ -e "$d/key" ]; then
	IFS= read -r key < "$d/key"
	printf '%s\n' "$key"
fi
exit 0
`

// fakeSystemctl imitates `systemctl --user`. Flag files: manager-down, fail-<verb> (any
// unit), fail-<verb>-<first unit>. Unit states (the is-active answer, default
// inactive) live in the files state (chimeralink.service) and socket-state
// (chimeralink.socket); a successful start or restart makes the named units active, stop
// makes them inactive. Every call is logged to systemctl.log.
const fakeSystemctl = `#!/bin/sh
d=$CHIMERALINK_FAKE_DIR
printf '%s\n' "$*" >> "$d/systemctl.log"
if [ "$1" != --user ]; then
	echo "fake systemctl: missing --user" >&2
	exit 2
fi
verb=$2
unit=$3
if [ -e "$d/fail-$verb" ] || [ -e "$d/fail-$verb-$unit" ]; then
	printf 'Job for %s failed because the control process exited with error code.\nSee "systemctl --user status %s" and "journalctl --user -xeu %s" for details.\n' "$unit" "$unit" "$unit" >&2
	exit 1
fi
statefile() {
	case $1 in
	chimeralink.socket) printf '%s' "$d/socket-state" ;;
	*) printf '%s' "$d/state" ;;
	esac
}
case $verb in
show-environment)
	if [ -e "$d/manager-down" ]; then
		echo "Failed to connect to bus: No medium found" >&2
		exit 1
	fi
	echo "HOME=/home/fake"
	;;
is-active)
	f=$(statefile "$unit")
	state=inactive
	if [ -e "$f" ]; then
		IFS= read -r state < "$f"
	fi
	printf '%s\n' "$state"
	[ "$state" = active ] || exit 3
	;;
start|restart|stop)
	new=active
	[ "$verb" = stop ] && new=inactive
	shift 2
	for u do
		printf '%s\n' "$new" > "$(statefile "$u")"
	done
	;;
esac
exit 0
`

// setState writes a fake unit state ("state" for chimeralink.service, "socket-state" for
// chimeralink.socket).
func setState(t *testing.T, dir, file, state string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(state+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeLoginctl imitates loginctl: show-user prints the Linger value (flag file linger),
// enable-linger succeeds only with the flag file linger-allowed.
const fakeLoginctl = `#!/bin/sh
d=$CHIMERALINK_FAKE_DIR
printf '%s\n' "$*" >> "$d/loginctl.log"
case $1 in
show-user)
	if [ -e "$d/linger" ]; then echo yes; else echo no; fi
	;;
--no-ask-password)
	if [ -e "$d/linger-allowed" ]; then
		: > "$d/linger"
		exit 0
	fi
	echo "Could not enable linger: Interactive authentication required." >&2
	exit 1
	;;
*)
	echo "fake loginctl: unexpected arguments: $*" >&2
	exit 2
	;;
esac
`

// fakeBrowser records its arguments, $WAYLAND_DISPLAY and /proc/self/stat as
// <name>.argc/.argN/.wayland/.stat; it fails when <name>.fail exists.
const fakeBrowser = `#!/bin/sh
d=$CHIMERALINK_FAKE_DIR
name=${0##*/}
rec=$d/$name.
` + recordArgs + `printf '%s' "${WAYLAND_DISPLAY-unset}" > "$d/$name.wayland"
IFS= read -r stat < /proc/$$/stat
printf '%s' "$stat" > "$d/$name.stat"
if [ -e "$d/$name.fail" ]; then
	echo "$name: Missing X server or \$DISPLAY" >&2
	exit 1
fi
exit 0
`

// --------------------------------------------------------------------------------
// Desktop session and notifications.

func TestHasDesktopSessionLinux(t *testing.T) {
	for _, tt := range []struct {
		display, wayland string
		want             bool
	}{
		{"", "", false}, {":0", "", true}, {"", "wayland-0", true}, {":1", "wayland-1", true},
	} {
		t.Setenv("DISPLAY", tt.display)
		t.Setenv("WAYLAND_DISPLAY", tt.wayland)
		if got := HasDesktopSession(); got != tt.want {
			t.Errorf("DISPLAY=%q WAYLAND_DISPLAY=%q: HasDesktopSession = %v", tt.display, tt.wayland, got)
		}
	}
}

// requestActions are the buttons of an incoming-transfer notification.
var requestActions = []Action{{"accept", "Accept"}, {"decline", "Decline"}, {"default", "Open ChimeraLink"}}

func TestNotifyWithActionsChoosesKey(t *testing.T) {
	home := tempXDG(t)
	state := fakeTools(t, map[string]string{"notify-send": fakeNotifySend})
	n := Notification{Title: "MacBook wants to send\n2 items", Body: "<b>Photos</b> & notes.txt\nCode 482 913"}

	for _, key := range []string{"accept", "decline", "default"} {
		if err := os.WriteFile(filepath.Join(state, "key"), []byte(key+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := NotifyWithActions(context.Background(), n, requestActions)
		if err != nil || got != key {
			t.Fatalf("NotifyWithActions = %q, %v; want %q", got, err, key)
		}
	}
	want := []string{
		"--app-name=ChimeraLink", "--icon=chimeralink", "--urgency=normal",
		"--action=accept=Accept", "--action=decline=Decline", "--action=default=Open ChimeraLink",
		"--wait", "--", "MacBook wants to send 2 items", "&lt;b&gt;Photos&lt;/b&gt; &amp; notes.txt\nCode 482 913",
	}
	if got := readArgs(t, filepath.Join(state, "call0.")); !slices.Equal(got, want) {
		t.Fatalf("argv = %q\nwant %q", got, want)
	}
	// Support was detected once for this notify-send.
	if calls := readLog(t, filepath.Join(state, "help.log")); len(calls) != 1 {
		t.Fatalf("notify-send --help ran %d times", len(calls))
	}

	// With the icon installed, its path is used; without a "default" action none is
	// added; output naming no requested action (or nothing: dismissed) gives "".
	icon := filepath.Join(home, ".local", "share", "icons", "hicolor", "256x256", "apps", "chimeralink.png")
	if err := writeFileIn(icon, iconPNG, 0o644); err != nil {
		t.Fatal(err)
	}
	for out, want := range map[string]string{"default\n": "", "\n": "", "accept\n": "accept"} {
		if err := os.WriteFile(filepath.Join(state, "key"), []byte(out), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := NotifyWithActions(context.Background(), n, requestActions[:2])
		if err != nil || got != want {
			t.Errorf("output %q: NotifyWithActions = %q, %v; want %q", out, got, err, want)
		}
	}
	args := readArgs(t, filepath.Join(state, "call3."))
	if args[1] != "--icon="+icon || slices.Contains(args, "--action=default=Open ChimeraLink") || !slices.Contains(args, "--action=decline=Decline") {
		t.Errorf("argv with installed icon = %q", args)
	}
	_ = os.Remove(filepath.Join(state, "key"))
	if got, err := NotifyWithActions(context.Background(), n, requestActions); got != "" || err != nil {
		t.Errorf("dismissed notification = %q, %v", got, err)
	}
}

func TestNotifyWithActionsFallbacks(t *testing.T) {
	tempXDG(t)
	n := Notification{Title: "Request", Body: "body"}

	// notify-send without --action/--wait: a plain notification instead.
	state := fakeTools(t, map[string]string{"notify-send": fakeNotifySend})
	touch(t, state, "old")
	if got, err := NotifyWithActions(context.Background(), n, requestActions); got != "" || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("old notify-send: %q, %v", got, err)
	}
	if got := readArgs(t, filepath.Join(state, "call0.")); !slices.Equal(got, []string{"--app-name=ChimeraLink", "--icon=chimeralink", "--", "Request", "body"}) {
		t.Fatalf("fallback notification argv = %q", got)
	}
	if _, err := os.Stat(filepath.Join(state, "call1.argc")); err == nil {
		t.Fatal("notify-send ran twice")
	}

	// notify-send fails (no notification server): ErrUnsupported, nothing shown again.
	state = fakeTools(t, map[string]string{"notify-send": fakeNotifySend})
	touch(t, state, "fail")
	got, err := NotifyWithActions(context.Background(), n, requestActions)
	if got != "" || !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "Failed to show notification") {
		t.Fatalf("failing notify-send: %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(state, "call1.argc")); err == nil {
		t.Fatal("plain notification shown after a failure")
	}

	// No notify-send at all.
	fakeTools(t, nil)
	if got, err := NotifyWithActions(context.Background(), n, requestActions); got != "" || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("without notify-send: %q, %v", got, err)
	}
}

func TestNotifyWithActionsCancel(t *testing.T) {
	tempXDG(t)
	for _, mode := range []string{"block", "ignore-int"} {
		t.Run(mode, func(t *testing.T) {
			state := fakeTools(t, map[string]string{"notify-send": fakeNotifySend})
			killPidFileOnCleanup(t, filepath.Join(state, "sleep.pid"))
			touch(t, state, mode)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				waitForFile(filepath.Join(state, "started"))
				cancel()
			}()
			start := time.Now()
			got, err := NotifyWithActions(ctx, Notification{Title: "Request"}, requestActions)
			if got != "" || !errors.Is(err, context.Canceled) {
				t.Fatalf("NotifyWithActions = %q, %v", got, err)
			}
			if d := time.Since(start); d > waitDelay+5*time.Second {
				t.Fatalf("returned %v after the start", d)
			}
			_, statErr := os.Stat(filepath.Join(state, "interrupted"))
			if mode == "block" && statErr != nil {
				t.Fatal("notify-send did not get SIGINT")
			}
		})
	}
	// A deadline on the context ends the wait the same way.
	state := fakeTools(t, map[string]string{"notify-send": fakeNotifySend})
	killPidFileOnCleanup(t, filepath.Join(state, "sleep.pid"))
	touch(t, state, "block")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if got, err := NotifyWithActions(ctx, Notification{Title: "Request"}, requestActions); got != "" || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("NotifyWithActions after the deadline = %q, %v", got, err)
	}
}

// --------------------------------------------------------------------------------
// systemd user service.

func TestServiceControlWithFakeSystemctl(t *testing.T) {
	tempXDG(t)
	isolateSystem(t)
	state := fakeTools(t, map[string]string{"systemctl": fakeSystemctl})
	log := filepath.Join(state, "systemctl.log")

	for value, want := range map[string]bool{"active": true, "activating": true, "reloading": true, "inactive": false, "failed": false, "deactivating": false} {
		if err := os.WriteFile(filepath.Join(state, "state"), []byte(value+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := ServiceActive(); got != want {
			t.Errorf("state %s: ServiceActive = %v", value, got)
		}
	}
	if got := readLog(t, log); len(got) == 0 || got[0] != "--user is-active chimeralink.service" {
		t.Fatalf("is-active calls = %q", got)
	}

	if err := StartService(false); err != nil {
		t.Fatal(err)
	}
	if err := StartService(true); err != nil {
		t.Fatal(err)
	}
	if err := StopService(); err != nil {
		t.Fatal(err)
	}
	want := []string{"--user start chimeralink.service", "--user restart chimeralink.service", "--user stop chimeralink.service"}
	if got := readLog(t, log); !slices.Equal(got, want) {
		t.Fatalf("calls = %q, want %q", got, want)
	}

	touch(t, state, "fail-start")
	err := StartService(false)
	wantMsg := `systemctl --user start chimeralink.service failed: Job for chimeralink.service failed because the control process exited with error code. See "systemctl --user status chimeralink.service" and "journalctl --user -xeu chimeralink.service" for details.`
	if err == nil || err.Error() != wantMsg {
		t.Fatalf("StartService error = %v\nwant %s", err, wantMsg)
	}

	if ServiceInstalled() {
		t.Fatal("ServiceInstalled without a unit file")
	}
	lp, _ := linuxLocations()
	if err := writeFileIn(lp.unit, []byte(specUnit), 0o644); err != nil {
		t.Fatal(err)
	}
	if !ServiceInstalled() || lp.unit != filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "systemd", "user", "chimeralink.service") {
		t.Fatalf("ServiceInstalled false with %s", lp.unit)
	}
	_ = os.Remove(filepath.Join(state, "fail-start"))
	readLog(t, log)

	// Without chimeralink.socket (an install from before it): StopUISocket has nothing to
	// stop and runs nothing.
	if err := StopUISocket(); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("StopUISocket without the socket unit = %v", err)
	}
	if got := readLog(t, log); len(got) != 0 {
		t.Fatalf("StopUISocket without the socket unit ran %q", got)
	}

	// With chimeralink.socket installed.
	if err := writeFileIn(lp.socket, []byte(specSocket), 0o644); err != nil {
		t.Fatal(err)
	}
	if lp.socket != filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "systemd", "user", "chimeralink.socket") {
		t.Fatalf("socket unit path %s", lp.socket)
	}
	// ServiceActive asks about the service only: a socket that listens while the
	// service is stopped is no running core.
	setState(t, state, "state", "inactive")
	setState(t, state, "socket-state", "active")
	if ServiceActive() {
		t.Fatal("ServiceActive with only the socket listening")
	}
	setState(t, state, "state", "activating") // started by a connection to the socket
	if !ServiceActive() {
		t.Fatal("ServiceActive false while the socket starts the service")
	}
	// StartService doesn't name the socket: the service's Wants=/After= start it.
	// StopService stops the socket (named first) and the service, so a connection
	// can't start the service again; StopUISocket stops only the socket.
	if err := StartService(false); err != nil {
		t.Fatal(err)
	}
	if err := StartService(true); err != nil {
		t.Fatal(err)
	}
	if err := StopService(); err != nil {
		t.Fatal(err)
	}
	if err := StopUISocket(); err != nil {
		t.Fatal(err)
	}
	want = []string{
		"--user is-active chimeralink.service", "--user is-active chimeralink.service",
		"--user start chimeralink.service", "--user restart chimeralink.service",
		"--user stop chimeralink.socket chimeralink.service", "--user stop chimeralink.socket",
	}
	if got := readLog(t, log); !slices.Equal(got, want) {
		t.Fatalf("calls = %q\nwant %q", got, want)
	}
	touch(t, state, "fail-stop-chimeralink.socket")
	err = StopUISocket()
	wantMsg = `systemctl --user stop chimeralink.socket failed: Job for chimeralink.socket failed because the control process exited with error code. See "systemctl --user status chimeralink.socket" and "journalctl --user -xeu chimeralink.socket" for details.`
	if err == nil || err.Error() != wantMsg || errors.Is(err, ErrUnsupported) {
		t.Fatalf("StopUISocket error = %v\nwant %s", err, wantMsg)
	}
	if err := StopService(); err == nil || !strings.Contains(err.Error(), "systemctl --user stop chimeralink.socket chimeralink.service failed") {
		t.Fatalf("StopService error = %v", err)
	}

	// Without systemctl.
	fakeTools(t, nil)
	if ServiceActive() {
		t.Fatal("ServiceActive without systemctl")
	}
	if err := StartService(false); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("StartService without systemctl = %v", err)
	}
	if err := StopService(); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("StopService without systemctl = %v", err)
	}
	if err := StopUISocket(); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("StopUISocket without systemctl = %v", err)
	}
}

func TestDefaultInstallOptionsLinux(t *testing.T) {
	tempXDG(t)
	isolateSystem(t)
	state := fakeTools(t, map[string]string{"systemctl": fakeSystemctl})
	if got := DefaultInstallOptions(); got != (InstallOptions{Service: true, Autostart: true}) {
		t.Errorf("with a user manager: %+v", got)
	}
	touch(t, state, "manager-down")
	if got := DefaultInstallOptions(); got != (InstallOptions{Service: false, Autostart: true}) {
		t.Errorf("without a user manager: %+v", got)
	}
	if err := os.MkdirAll(systemdRunDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := DefaultInstallOptions(); got != (InstallOptions{Service: true, Autostart: true}) {
		t.Errorf("systemd is PID 1: %+v", got)
	}
	if err := os.Remove(systemdRunDir); err != nil {
		t.Fatal(err)
	}
	fakeTools(t, nil)
	if got := DefaultInstallOptions(); got != (InstallOptions{Service: false, Autostart: true}) {
		t.Errorf("without systemd: %+v", got)
	}
}

func TestLingerDetection(t *testing.T) {
	isolateSystem(t)
	state := fakeTools(t, map[string]string{"loginctl": fakeLoginctl})
	if lingerEnabled("ann") {
		t.Fatal("linger reported on")
	}
	touch(t, state, "linger")
	if !lingerEnabled("ann") {
		t.Fatal("linger reported off")
	}
	if got := readLog(t, filepath.Join(state, "loginctl.log")); !slices.Equal(got, []string{
		"show-user ann --property=Linger --value", "show-user ann --property=Linger --value",
	}) {
		t.Fatalf("loginctl calls = %q", got)
	}
	// Without loginctl: the flag file of /var/lib/systemd/linger.
	fakeTools(t, nil)
	if err := writeFileIn(filepath.Join(lingerDir, "ann"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if !lingerEnabled("ann") || lingerEnabled("bob") || lingerEnabled("") {
		t.Fatal("linger flag files misread")
	}
}

func TestUnitHome(t *testing.T) {
	tempXDG(t)
	if got := unitHome(); got != "" {
		if u, err := user.Current(); err == nil && !samePath(u.HomeDir, got) {
			t.Fatalf("unitHome = %q for an account whose home is %q", got, u.HomeDir)
		}
	}
	u, err := user.Current()
	if err != nil || u.HomeDir == "" || !filepath.IsAbs(u.HomeDir) {
		t.Skip("no account home directory")
	}
	t.Setenv("HOME", u.HomeDir)
	if got := unitHome(); got != u.HomeDir {
		t.Fatalf("unitHome = %q, want %q", got, u.HomeDir)
	}
}

func TestDependencyNotes(t *testing.T) {
	isolateSystem(t)
	fakeTools(t, nil)
	if notes := dependencyNotes(true, true); len(notes) != 4 ||
		!strings.Contains(notes[0], "wl-clipboard") || !strings.Contains(notes[1], "libnotify-bin") ||
		!strings.Contains(notes[2], "Chrome") || !strings.Contains(notes[3], "zenity") {
		t.Fatalf("notes = %q", notes)
	}
	if notes := dependencyNotes(true, false); len(notes) != 3 || strings.Contains(strings.Join(notes, " "), "wl-clipboard") {
		t.Fatalf("X11 notes = %q", notes)
	}
	if notes := dependencyNotes(false, false); len(notes) != 0 {
		t.Fatalf("headless notes = %q", notes)
	}
	fakeTools(t, map[string]string{"wl-copy": "#!/bin/sh\n", "notify-send": "#!/bin/sh\n", "chromium": "#!/bin/sh\n", "kdialog": "#!/bin/sh\n"})
	if notes := dependencyNotes(true, true); len(notes) != 0 {
		t.Fatalf("notes with everything installed = %q", notes)
	}

	// Detection of the machine's desktop.
	fakeTools(t, nil)
	if notes := desktopDependencyNotes(); len(notes) != 0 {
		t.Fatalf("headless machine: %q", notes)
	}
	if err := os.MkdirAll(waylandSessionsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if notes := desktopDependencyNotes(); len(notes) != 4 {
		t.Fatalf("machine with Wayland sessions: %q", notes)
	}
	if err := os.Remove(waylandSessionsDir); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DISPLAY", ":0")
	if notes := desktopDependencyNotes(); len(notes) != 3 {
		t.Fatalf("X11 session: %q", notes)
	}
}

// --------------------------------------------------------------------------------
// SelfInstallWith / Uninstall.

// installedFiles returns every file SelfInstallWith{Service, Autostart} creates.
func installedFiles(lp linuxPaths) []string {
	return []string{lp.bin, lp.mainDesktop, lp.sendDesktop, lp.icon, lp.nautilus, lp.dolphin, lp.autostart, lp.unit, lp.socket}
}

// checkInstalled verifies the files of a full install for the running executable.
func checkInstalled(t *testing.T, lp linuxPaths) {
	t.Helper()
	for _, p := range installedFiles(lp) {
		if !fileExists(p) {
			t.Errorf("%s was not created", p)
		}
	}
	exe, err := ExecutablePath()
	if err != nil {
		t.Fatal(err)
	}
	src, _ := os.ReadFile(exe)
	dst, _ := os.ReadFile(lp.bin)
	if len(src) == 0 || !bytes.Equal(src, dst) {
		t.Errorf("installed binary differs from the running one (%d vs %d bytes)", len(dst), len(src))
	}
	if fi, err := os.Stat(lp.bin); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("installed binary mode: %v %v", fi, err)
	}
	unit, _ := os.ReadFile(lp.unit)
	want, err := serviceUnit(lp.bin, unitHome())
	if err != nil || !bytes.Equal(unit, want) {
		t.Errorf("unit file:\n%s\nwant:\n%s (%v)", unit, want, err)
	}
	execStart := strings.Split(string(unit), "\n")[execStartLine]
	if execStart != "ExecStart=%h/.local/bin/chimeralink serve --headless" && execStart != "ExecStart="+lp.bin+" serve --headless" {
		t.Errorf("unexpected %s", execStart)
	}
	// keepFiles' config.json has no ui_port: the default port.
	if socket := string(mustRead(t, lp.socket)); socket != specSocket {
		t.Errorf("socket unit:\n%s\nwant:\n%s", socket, specSocket)
	}
	if fi, err := os.Stat(lp.socket); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("socket unit mode: %v %v", fi, err)
	}
	auto, _ := os.ReadFile(lp.autostart)
	if !autostartTargets(auto, lp.bin) || !strings.Contains(string(auto), "--background") {
		t.Errorf("autostart entry:\n%s", auto)
	}
	main := parseDesktopGroup(mustRead(t, lp.mainDesktop), "Desktop Entry")
	if args, ok := parseDesktopExec(main["Exec"]); !ok || !slices.Equal(args, []string{lp.bin, "open-url", "%u"}) || main["StartupWMClass"] != "ChimeraLink" {
		t.Errorf("launcher = %v", main)
	}
	if script := string(mustRead(t, lp.nautilus)); !strings.Contains(script, "NAUTILUS_SCRIPT_SELECTED_FILE_PATHS") || !strings.Contains(script, "exec "+shellQuote(lp.bin)+` send "$@"`) {
		t.Errorf("Nautilus script:\n%s", script)
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// hasLine reports whether one of lines contains every part.
func hasLine(lines []string, parts ...string) bool {
	return slices.ContainsFunc(lines, func(l string) bool {
		for _, p := range parts {
			if !strings.Contains(l, p) {
				return false
			}
		}
		return true
	})
}

// keepFiles creates a settings file and a received file that Uninstall must keep.
func keepFiles(t *testing.T, home string) []string {
	t.Helper()
	keep := []string{filepath.Join(home, ".config", "chimeralink", "config.json"), filepath.Join(home, "Downloads", "photo.jpg")}
	for _, p := range keep {
		if err := writeFileIn(p, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return keep
}

// TestSelfInstallWithoutSystemd is the container case: no systemd at all.
func TestSelfInstallWithoutSystemd(t *testing.T) {
	home := tempXDG(t)
	isolateSystem(t)
	fakeTools(t, nil) // no systemctl, loginctl, xdg-mime, browsers…
	keep := keepFiles(t, home)

	res, err := SelfInstallWith(InstallOptions{Service: true, Autostart: true})
	if err != nil {
		t.Fatal(err)
	}
	lp, _ := linuxLocations()
	checkInstalled(t, lp)
	if res.Relaunch != lp.bin || !hasLine(res.Installed, "ChimeraLink installed to "+lp.bin) ||
		!hasLine(res.Installed, "service file", lp.unit, lp.socket, "not started") || !hasLine(res.Installed, "start at login") {
		t.Errorf("result = %+v", res)
	}
	if !hasLine(res.Notes, "systemctl was not found", serviceStartCommands) {
		t.Errorf("no note about systemctl: %q", res.Notes)
	}
	if hasLine(res.Notes, "enable-linger") {
		t.Errorf("linger advice without systemd: %q", res.Notes)
	}
	if !hasLine(res.Notes, "PATH") {
		t.Errorf("no PATH note: %q", res.Notes)
	}

	if err := Uninstall(); err != nil {
		t.Fatal(err)
	}
	for _, p := range append(installedFiles(lp), lp.nemo, lp.caja, lp.dolphinOld) {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s was not removed", p)
		}
	}
	for _, p := range keep {
		if !fileExists(p) {
			t.Errorf("%s was removed", p)
		}
	}
}

// TestSelfInstallInContainer runs the install with the real $PATH on a machine without
// systemd (such as the Debian container the Linux tests run in); elsewhere it is
// skipped so that it can never reach a real service manager.
func TestSelfInstallInContainer(t *testing.T) {
	if p, ok := lookPath("systemctl", "loginctl"); ok {
		t.Skipf("systemd is installed (%s); the fake-systemd tests cover this machine", p)
	}
	home := tempXDG(t)
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "")
	keep := keepFiles(t, home)
	res, err := SelfInstallWith(InstallOptions{Service: true, Autostart: true})
	if err != nil {
		t.Fatal(err)
	}
	lp, _ := linuxLocations()
	checkInstalled(t, lp)
	if !hasLine(res.Notes, "systemctl was not found", serviceStartCommands) {
		t.Errorf("no note about systemctl: %q", res.Notes)
	}
	t.Logf("installed: %q", res.Installed)
	t.Logf("notes: %q", res.Notes)
	if err := Uninstall(); err != nil {
		t.Fatal(err)
	}
	for _, p := range installedFiles(lp) {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s was not removed", p)
		}
	}
	for _, p := range keep {
		if !fileExists(p) {
			t.Errorf("%s was removed", p)
		}
	}
}

func TestSelfInstallWithFakeSystemd(t *testing.T) {
	home := tempXDG(t)
	isolateSystem(t)
	state := fakeTools(t, map[string]string{"systemctl": fakeSystemctl, "loginctl": fakeLoginctl})
	sysLog, loginLog := filepath.Join(state, "systemctl.log"), filepath.Join(state, "loginctl.log")
	keep := keepFiles(t, home)
	name := accountName()
	lp, _ := linuxLocations()

	// First install: enable both units, start the (new) socket, then the service;
	// lingering cannot be enabled without a password.
	res, err := SelfInstallWith(InstallOptions{Service: true, Autostart: true})
	if err != nil {
		t.Fatal(err)
	}
	checkInstalled(t, lp)
	want := []string{
		"--user show-environment", "--user daemon-reload",
		"--user enable chimeralink.socket", "--user enable chimeralink.service",
		"--user is-active chimeralink.service",
		"--user restart chimeralink.socket", "--user start chimeralink.service",
	}
	if got := readLog(t, sysLog); !slices.Equal(got, want) {
		t.Fatalf("systemctl calls = %q\nwant %q", got, want)
	}
	who := name
	if who == "" {
		who = strconv.Itoa(os.Getuid())
	}
	if got := readLog(t, loginLog); !slices.Equal(got, []string{"show-user " + who + " --property=Linger --value", "--no-ask-password enable-linger"}) {
		t.Fatalf("loginctl calls = %q", got)
	}
	if !hasLine(res.Installed, "enabled and started") || !slices.Contains(res.Notes, lingerNote(name)) {
		t.Errorf("result = %+v", res)
	}

	// Upgrade while the service runs (both units active now) with the same socket
	// file: only the service restarts, the socket keeps the port; lingering can be
	// turned on now.
	touch(t, state, "linger-allowed")
	res, err = SelfInstallWith(InstallOptions{Service: true, Autostart: true})
	if err != nil {
		t.Fatal(err)
	}
	want = []string{
		"--user show-environment", "--user daemon-reload",
		"--user enable chimeralink.socket", "--user enable chimeralink.service",
		"--user is-active chimeralink.service",
		"--user restart chimeralink.service",
	}
	if got := readLog(t, sysLog); !slices.Equal(got, want) {
		t.Fatalf("upgrade: systemctl calls = %q\nwant %q", got, want)
	}
	if !hasLine(res.Installed, "restarted") || !hasLine(res.Installed, "Lingering turned on") || hasLine(res.Notes, "enable-linger") {
		t.Errorf("upgrade result = %+v", res)
	}
	if got := readLog(t, loginLog); len(got) != 2 {
		t.Fatalf("upgrade: loginctl calls = %q", got)
	}

	// Lingering already on: only checked.
	res, _ = SelfInstallWith(InstallOptions{Service: true})
	if got := readLog(t, loginLog); len(got) != 1 || !hasLine(res.Installed, "Lingering is on") {
		t.Errorf("linger on: calls %q, result %+v", got, res)
	}
	readLog(t, sysLog)

	// The service fails to start: a note with systemctl's message.
	if err := os.WriteFile(filepath.Join(state, "state"), []byte("failed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	touch(t, state, "fail-start")
	res, err = SelfInstallWith(InstallOptions{Service: true})
	if err != nil {
		t.Fatal(err)
	}
	if !hasLine(res.Notes, "could not be started", "Job for chimeralink.service failed", "systemctl --user status chimeralink.service") || hasLine(res.Installed, "started") {
		t.Errorf("failed start: %+v", res)
	}
	_ = os.Remove(filepath.Join(state, "fail-start"))
	readLog(t, sysLog)

	// No user manager (SSH without a session, sudo -u…): unit written, commands noted.
	touch(t, state, "manager-down")
	res, err = SelfInstallWith(InstallOptions{Service: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := readLog(t, sysLog); !slices.Equal(got, []string{"--user show-environment"}) {
		t.Errorf("manager down: systemctl calls = %q", got)
	}
	if !hasLine(res.Notes, "cannot reach your systemd user manager", serviceStartCommands) || !fileExists(lp.unit) || !fileExists(lp.socket) ||
		!hasLine(res.Installed, lp.unit, lp.socket, "not started") {
		t.Errorf("manager down: %+v", res)
	}
	_ = os.Remove(filepath.Join(state, "manager-down"))

	// Installing without the service leaves the existing units alone, with a hint.
	res, _ = SelfInstallWith(InstallOptions{})
	if got := readLog(t, sysLog); len(got) != 0 {
		t.Errorf("--no-service ran systemctl: %q", got)
	}
	if !hasLine(res.Notes, "earlier install", "systemctl --user restart chimeralink.service", "systemctl --user disable --now chimeralink.socket chimeralink.service") {
		t.Errorf("--no-service notes = %q", res.Notes)
	}

	// Uninstall stops (socket first), disables and forgets both units; leftover enable
	// symlinks go too.
	for link, target := range map[string]string{lp.unitLink: lp.unit, lp.socketLink: lp.socket} {
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	if err := Uninstall(); err != nil {
		t.Fatal(err)
	}
	if got := readLog(t, sysLog); !slices.Equal(got, []string{
		"--user stop chimeralink.socket chimeralink.service", "--user disable chimeralink.socket chimeralink.service", "--user daemon-reload",
	}) {
		t.Errorf("uninstall: systemctl calls = %q", got)
	}
	for _, p := range append(installedFiles(lp), lp.unitLink, lp.socketLink) {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s was not removed", p)
		}
	}
	for _, p := range keep {
		if !fileExists(p) {
			t.Errorf("%s was removed", p)
		}
	}
	// A second Uninstall has nothing to stop.
	if err := Uninstall(); err != nil {
		t.Fatal(err)
	}
	if got := readLog(t, sysLog); len(got) != 0 {
		t.Errorf("second uninstall: systemctl calls = %q", got)
	}
}

// setUIPort writes config.json (in the default config directory) with ui_port port.
func setUIPort(t *testing.T, port int) {
	t.Helper()
	dir, err := ConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeFileIn(filepath.Join(dir, "config.json"), []byte(`{"first_run_done":true,"ui_port":`+strconv.Itoa(port)+`}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

// installCalls runs SelfInstallWith{Service: true} and returns the systemctl calls after
// the four that every install with a reachable manager makes (show-environment,
// daemon-reload, enable chimeralink.socket, enable chimeralink.service).
func installCalls(t *testing.T, sysLog string) (InstallResult, []string) {
	t.Helper()
	res, err := SelfInstallWith(InstallOptions{Service: true})
	if err != nil {
		t.Fatal(err)
	}
	got := readLog(t, sysLog)
	head := []string{"--user show-environment", "--user daemon-reload", "--user enable chimeralink.socket", "--user enable chimeralink.service"}
	if len(got) < len(head) || !slices.Equal(got[:len(head)], head) {
		t.Fatalf("systemctl calls = %q, want them to start with %q", got, head)
	}
	return res, got[len(head):]
}

// TestSelfInstallSocketOrdering checks the install/update ordering of socket
// activation: the socket is (re)started only when its file is new or changed, and
// before the service is (re)started; otherwise it is left alone so that an update
// never frees the port.
func TestSelfInstallSocketOrdering(t *testing.T) {
	tempXDG(t)
	isolateSystem(t)
	state := fakeTools(t, map[string]string{"systemctl": fakeSystemctl, "loginctl": fakeLoginctl})
	touch(t, state, "linger")
	sysLog := filepath.Join(state, "systemctl.log")
	lp, _ := linuxLocations()
	socketFor := func(port int) string {
		return strings.Replace(specSocket, ":47475\n", ":"+strconv.Itoa(port)+"\n", 1)
	}

	// New install on a custom port from config.json.
	setUIPort(t, 47601)
	if _, calls := installCalls(t, sysLog); !slices.Equal(calls, []string{
		"--user is-active chimeralink.service", "--user restart chimeralink.socket", "--user start chimeralink.service",
	}) {
		t.Fatalf("new install: %q", calls)
	}
	if got := string(mustRead(t, lp.socket)); got != socketFor(47601) {
		t.Fatalf("socket unit:\n%s", got)
	}

	// Update with the same socket file while both run: the socket is left alone.
	before, _ := os.Stat(lp.socket)
	res, calls := installCalls(t, sysLog)
	if !slices.Equal(calls, []string{"--user is-active chimeralink.service", "--user restart chimeralink.service"}) {
		t.Fatalf("update with an unchanged socket: %q", calls)
	}
	if after, _ := os.Stat(lp.socket); !after.ModTime().Equal(before.ModTime()) {
		t.Error("unchanged socket unit rewritten")
	}
	if !hasLine(res.Installed, "restarted to run this version") {
		t.Errorf("update result = %+v", res)
	}

	// Update after the UI port changed: the socket restarts (new port) before the
	// service restarts and gets it.
	setUIPort(t, 47602)
	if _, calls := installCalls(t, sysLog); !slices.Equal(calls, []string{
		"--user is-active chimeralink.service", "--user is-active chimeralink.socket",
		"--user restart chimeralink.socket", "--user restart chimeralink.service",
	}) {
		t.Fatalf("update with a new port: %q", calls)
	}
	if got := string(mustRead(t, lp.socket)); got != socketFor(47602) {
		t.Fatalf("socket unit after the port change:\n%s", got)
	}

	// Upgrade from an install without the socket: the running service may hold the
	// port itself, so the socket isn't started on its own (it couldn't bind); the
	// service restart stops it, starts the socket, then the service (Wants=/After=).
	if err := os.Remove(lp.socket); err != nil {
		t.Fatal(err)
	}
	setState(t, state, "socket-state", "inactive")
	res, calls = installCalls(t, sysLog)
	if !slices.Equal(calls, []string{
		"--user is-active chimeralink.service", "--user is-active chimeralink.socket", "--user restart chimeralink.service",
	}) {
		t.Fatalf("upgrade from before the socket: %q", calls)
	}
	if got := string(mustRead(t, lp.socket)); got != socketFor(47602) || hasLine(res.Notes, "socket") || hasLine(res.Notes, "service") {
		t.Fatalf("upgrade from before the socket: notes %q, socket unit:\n%s", res.Notes, got)
	}

	// Stopped service (a quit stopped both): an unchanged socket is started by the
	// service's Wants=, not on its own; a changed one is restarted first.
	setState(t, state, "state", "inactive")
	setState(t, state, "socket-state", "inactive")
	if _, calls := installCalls(t, sysLog); !slices.Equal(calls, []string{"--user is-active chimeralink.service", "--user start chimeralink.service"}) {
		t.Fatalf("stopped service, same socket: %q", calls)
	}
	setState(t, state, "state", "inactive")
	setUIPort(t, 47603)
	if _, calls := installCalls(t, sysLog); !slices.Equal(calls, []string{
		"--user is-active chimeralink.service", "--user restart chimeralink.socket", "--user start chimeralink.service",
	}) {
		t.Fatalf("stopped service, new port: %q", calls)
	}

	// The socket can't bind (another program has the port): a note, and the service
	// still starts (Wants=, not Requires=).
	setState(t, state, "state", "inactive")
	touch(t, state, "fail-restart-chimeralink.socket")
	setUIPort(t, 47604)
	res, calls = installCalls(t, sysLog)
	if !slices.Equal(calls, []string{
		"--user is-active chimeralink.service", "--user restart chimeralink.socket", "--user start chimeralink.service",
	}) {
		t.Fatalf("socket failure: %q", calls)
	}
	if !hasLine(res.Notes, "couldn't reserve its window port 127.0.0.1:47604", "Job for chimeralink.socket failed", "systemctl --user status chimeralink.socket") ||
		!hasLine(res.Installed, "started") {
		t.Errorf("socket failure result = %+v", res)
	}
	_ = os.Remove(filepath.Join(state, "fail-restart-chimeralink.socket"))

	// A failing socket enable is a note; the service is still enabled and started.
	setState(t, state, "state", "inactive")
	touch(t, state, "fail-enable-chimeralink.socket")
	res, calls = installCalls(t, sysLog)
	if !slices.Equal(calls, []string{"--user is-active chimeralink.service", "--user start chimeralink.service"}) ||
		!hasLine(res.Notes, "chimeralink.socket", "could not be enabled", "still starts with the service") ||
		!hasLine(res.Installed, "enabled and started") {
		t.Fatalf("socket enable failure: calls %q, result %+v", calls, res)
	}
	_ = os.Remove(filepath.Join(state, "fail-enable-chimeralink.socket"))
}

// TestSelfInstallInsideCoreDefersStart: the first-run self-install runs inside a core
// that serves its window on the UI port. chimeralink.socket couldn't bind it until that core
// has quit (and the service would start without it), so both units are enabled but
// not started; the next StartService (the relaunched companion starts an installed,
// stopped service) starts the socket and then the service.
func TestSelfInstallInsideCoreDefersStart(t *testing.T) {
	tempXDG(t)
	isolateSystem(t)
	state := fakeTools(t, map[string]string{"systemctl": fakeSystemctl, "loginctl": fakeLoginctl})
	touch(t, state, "linger")
	sysLog := filepath.Join(state, "systemctl.log")
	lp, _ := linuxLocations()

	ln, err := net.Listen("tcp", "127.0.0.1:0") // this "core's" UI port
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	setUIPort(t, port)
	res, calls := installCalls(t, sysLog)
	if !slices.Equal(calls, []string{"--user is-active chimeralink.service"}) {
		t.Fatalf("calls = %q", calls)
	}
	if !hasLine(res.Installed, "chimeralink.service", "enabled", "once this ChimeraLink has quit") || hasLine(res.Installed, "enabled and started") ||
		hasLine(res.Notes, "socket") || hasLine(res.Notes, "service") || hasLine(res.Notes, "window port") {
		t.Fatalf("result = %+v", res)
	}
	if !strings.Contains(string(mustRead(t, lp.socket)), "\nListenStream=127.0.0.1:"+strconv.Itoa(port)+"\n") {
		t.Fatal("socket unit not written for the configured port")
	}
	// The companion relaunched from the install location starts the stopped service;
	// systemd starts the socket first (Wants=/After=).
	if !ServiceInstalled() || ServiceActive() {
		t.Fatal("service not installed, or reported active")
	}
	if err := StartService(false); err != nil {
		t.Fatal(err)
	}
	if got := readLog(t, sysLog); !slices.Equal(got, []string{"--user is-active chimeralink.service", "--user start chimeralink.service"}) {
		t.Fatalf("companion: %q", got)
	}

	// Once that core has quit, an install starts the service as usual.
	ln.Close()
	setState(t, state, "state", "inactive")
	if _, calls := installCalls(t, sysLog); !slices.Equal(calls, []string{"--user is-active chimeralink.service", "--user start chimeralink.service"}) {
		t.Fatalf("after the quit: %q", calls)
	}
}

// TestListensOn: the check behind TestSelfInstallInsideCoreDefersStart finds this
// process's listening TCP sockets on loopback and wildcard addresses only.
func TestListensOn(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if !listensOn(port) {
		t.Fatal("loopback listener not found")
	}
	// A connection to the port (client or accepted side) isn't a listener.
	c, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	s, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	if listensOn(port) {
		t.Fatal("closed listener still found (connections on the port must not count)")
	}
	c.Close()
	s.Close()

	// UDP on the port isn't a listener either.
	u, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	if listensOn(u.LocalAddr().(*net.UDPAddr).Port) {
		t.Fatal("UDP socket reported")
	}

	// Wildcard listeners block 127.0.0.1:<port> too.
	wild, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer wild.Close()
	if !listensOn(wild.Addr().(*net.TCPAddr).Port) {
		t.Fatal("wildcard listener not found")
	}
	if six, err := net.Listen("tcp6", "[::1]:0"); err == nil {
		defer six.Close()
		if !listensOn(six.Addr().(*net.TCPAddr).Port) {
			t.Fatal("IPv6 loopback listener not found")
		}
	}
}

func TestSelfInstallUsesDefaultOptions(t *testing.T) {
	tempXDG(t)
	isolateSystem(t)
	state := fakeTools(t, map[string]string{"systemctl": fakeSystemctl, "loginctl": fakeLoginctl})
	touch(t, state, "linger")
	lp, _ := linuxLocations()
	if _, err := SelfInstall(); err != nil {
		t.Fatal(err)
	}
	if !fileExists(lp.unit) || !fileExists(lp.autostart) || !hasLine(readLog(t, filepath.Join(state, "systemctl.log")), "start chimeralink.service") {
		t.Fatal("SelfInstall with a user manager did not set up the service and login item")
	}
	if err := Uninstall(); err != nil {
		t.Fatal(err)
	}

	fakeTools(t, nil) // no systemd: {Service: false, Autostart: true}
	res, err := SelfInstall()
	if err != nil {
		t.Fatal(err)
	}
	if fileExists(lp.unit) || !fileExists(lp.autostart) || !fileExists(lp.bin) || !res.LoginItem {
		t.Fatalf("SelfInstall without systemd: wrong files (login item reported %v)", res.LoginItem)
	}
	// Without Autostart an existing login item is removed.
	if res, err := SelfInstallWith(InstallOptions{}); err != nil || pathExists(lp.autostart) || res.LoginItem {
		t.Fatalf("login item kept: %v (reported %v)", err, res.LoginItem)
	}
	if err := Uninstall(); err != nil {
		t.Fatal(err)
	}
	if _, err := SelfInstallWith(InstallOptions{}); err != nil || fileExists(lp.autostart) || fileExists(lp.unit) {
		t.Fatalf("SelfInstallWith{} created a login item or unit: %v", err)
	}
}

// TestSelfInstallWithoutAutostartRemovesLoginItem: installing with Autostart false
// removes an existing ChimeraLink login item whatever it starts (an earlier install, a
// copy run from Downloads, one added by hand), instead of re-pointing it.
func TestSelfInstallWithoutAutostartRemovesLoginItem(t *testing.T) {
	home := tempXDG(t)
	isolateSystem(t)
	fakeTools(t, nil)
	lp, _ := linuxLocations()
	exe, err := ExecutablePath()
	if err != nil {
		t.Fatal(err)
	}
	disabled := bytes.Replace(autostartEntry(lp.bin), []byte("X-GNOME-Autostart-enabled=true"), []byte("X-GNOME-Autostart-enabled=false"), 1)
	for _, tt := range []struct {
		name  string
		entry []byte
	}{
		{"an earlier install", autostartEntry(lp.bin)},
		{"the running copy", autostartEntry(exe)},
		{"a copy in Downloads", autostartEntry(filepath.Join(home, "Downloads", "chimeralink"))},
		{"added by hand", []byte("[Desktop Entry]\nType=Application\nName=ChimeraLink\nExec=chimeralink --background\n")},
		{"turned off in GNOME", disabled},
	} {
		if err := writeFileIn(lp.autostart, tt.entry, 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := SelfInstallWith(InstallOptions{})
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if pathExists(lp.autostart) || res.LoginItem || hasLine(res.Notes, "login") {
			t.Errorf("%s: login item left (reported %v), notes %q", tt.name, res.LoginItem, res.Notes)
		}
		if LaunchAtLogin() {
			t.Errorf("%s: LaunchAtLogin after the removal", tt.name)
		}
	}
	// A symlinked entry: the link goes, its target stays.
	target := filepath.Join(home, "my-chimeralink.desktop")
	if err := os.WriteFile(target, autostartEntry(lp.bin), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, lp.autostart); err != nil {
		t.Fatal(err)
	}
	if res, err := SelfInstallWith(InstallOptions{}); err != nil || pathExists(lp.autostart) || res.LoginItem || !fileExists(target) {
		t.Errorf("symlinked entry: %v, login item %v", err, res.LoginItem)
	}

	// With Autostart the entry is written for the installed copy.
	res, err := SelfInstallWith(InstallOptions{Autostart: true})
	if err != nil || !res.LoginItem || !autostartTargets(mustRead(t, lp.autostart), lp.bin) {
		t.Fatalf("Autostart: %v, login item %v", err, res.LoginItem)
	}

	// An entry that can't be removed: a note, and the result says it is still there.
	if err := os.Remove(lp.autostart); err != nil {
		t.Fatal(err)
	}
	if err := writeFileIn(filepath.Join(lp.autostart, "keep"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = SelfInstallWith(InstallOptions{})
	if err != nil || !res.LoginItem || !hasLine(res.Notes, "Could not stop ChimeraLink from starting at login", lp.autostart) {
		t.Fatalf("unremovable entry: %v, login item %v, notes %q", err, res.LoginItem, res.Notes)
	}
}

func TestSelfInstallSameFile(t *testing.T) {
	home := tempXDG(t)
	isolateSystem(t)
	fakeTools(t, nil)
	exe, err := ExecutablePath()
	if err != nil {
		t.Fatal(err)
	}
	// ~/.local/bin/chimeralink is the running executable (here through a symlink): nothing
	// is copied and there is nothing to relaunch.
	dst := filepath.Join(home, ".local", "bin", "chimeralink")
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, dst); err != nil {
		t.Fatal(err)
	}
	res, err := SelfInstallWith(InstallOptions{Autostart: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Relaunch != "" || !isSymlink(dst) {
		t.Fatalf("source == destination: relaunch %q, symlink kept %v", res.Relaunch, isSymlink(dst))
	}
	if !sameFile(exe, dst) || sameFile(exe, filepath.Join(home, "missing")) {
		t.Fatal("sameFile")
	}
	// A hard link counts as the same file too (when the file system allows one).
	link := filepath.Join(t.TempDir(), "hard")
	if err := os.Link(exe, link); err == nil && !sameFile(exe, link) {
		t.Fatal("hard link not recognised")
	}
}

// --------------------------------------------------------------------------------
// App window.

// procSession returns the session id (field 6) of a /proc/<pid>/stat line.
func procSession(t *testing.T, stat string) string {
	t.Helper()
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		t.Fatalf("bad stat line %q", stat)
	}
	f := strings.Fields(stat[i+1:]) // state ppid pgrp session …
	if len(f) < 4 {
		t.Fatalf("bad stat line %q", stat)
	}
	return f[3]
}

func TestOpenAppWindowLinux(t *testing.T) {
	isolateSystem(t)
	state := fakeTools(t, map[string]string{
		"google-chrome": fakeBrowser,
		"chromium":      fakeBrowser,
		"xdg-open":      "#!/bin/sh\nprintf '%s' \"$1\" > \"$CHIMERALINK_FAKE_DIR/xdg-open.url\"\n",
	})
	t.Setenv("WAYLAND_DISPLAY", "wayland-0")
	const u = "http://127.0.0.1:47475/#token=0123abcd&x=1"
	want := []string{"--app=" + u, "--class=ChimeraLink", "--window-size=1000,720"}
	if got := chromiumAppArgs(u); !slices.Equal(got, want) {
		t.Fatalf("chromiumAppArgs = %q", got)
	}

	if err := OpenAppWindow(u); err != nil {
		t.Fatal(err)
	}
	if got := readArgs(t, filepath.Join(state, "google-chrome.")); !slices.Equal(got, want) {
		t.Fatalf("browser argv = %q, want %q", got, want)
	}
	if got := string(mustRead(t, filepath.Join(state, "google-chrome.wayland"))); got != "wayland-0" {
		t.Fatalf("WAYLAND_DISPLAY in the browser = %q", got)
	}
	// Started in a session of its own (it outlives ChimeraLink and its terminal).
	own := procSession(t, string(mustRead(t, "/proc/self/stat")))
	if got := procSession(t, string(mustRead(t, filepath.Join(state, "google-chrome.stat")))); got == own {
		t.Fatalf("browser shares our session %s", own)
	}

	// The first browser fails: the next one is tried.
	touch(t, state, "google-chrome.fail")
	if err := OpenAppWindow(u); err != nil {
		t.Fatal(err)
	}
	if got := readArgs(t, filepath.Join(state, "chromium.")); !slices.Equal(got, want) {
		t.Fatalf("second browser argv = %q", got)
	}
	// Every browser fails: the default browser through xdg-open.
	touch(t, state, "chromium.fail")
	if err := OpenAppWindow(u); err != nil {
		t.Fatal(err)
	}
	if got := string(mustRead(t, filepath.Join(state, "xdg-open.url"))); got != u {
		t.Fatalf("xdg-open got %q", got)
	}
}
