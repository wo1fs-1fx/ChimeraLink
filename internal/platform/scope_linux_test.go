//go:build linux

package platform

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Long-lived GUI helpers started by a systemd unit (the background service) run in a
// systemd scope of their own and in the home directory (docs/SPEC.md §8.1). The tests
// use fake programs only: $PATH is a directory of shell scripts.

// recordCall is shell code recording one call of a fake program into $CHIMERALINK_FAKE_DIR
// as <name>.<n>.argc/.argN (readArgs), <name>.<n>.env (the environment the program was
// started with, one variable per line, from /proc: the shell itself repairs a stale
// $PWD) and <name>.<n>.pwd (the physical working directory). n counts the calls of
// that program from 0.
const recordCall = `d=$CHIMERALINK_FAKE_DIR
name=${0##*/}
n=0
while [ -e "$d/$name.$n.argc" ]; do n=$((n + 1)); done
rec=$d/$name.$n.
` + recordArgs + `/usr/bin/tr '\0' '\n' < /proc/$$/environ > "${rec}env"
pwd -P > "${rec}pwd"
`

// fakeHelper records each call and its standard input (<name>.<n>.stdin), and fails
// (exit status 4) when <name>.fail exists.
const fakeHelper = "#!/bin/sh\n" + recordCall + `/bin/cat > "${rec}stdin"
if [ -e "$d/$name.fail" ]; then
	echo "$name: no method available for opening the target" >&2
	exit 4
fi
exit 0
`

// fakeSystemdRun records each call (leaving standard input to the helper), then
// executes the command after "--" like `systemd-run --scope` does (same process,
// environment and working directory); the probe's command "true" just succeeds. Flag
// files in $CHIMERALINK_FAKE_DIR: systemd-run.fail (the manager refuses every scope, like
// "Access denied" or a stale socket), systemd-run.old (systemd before 254: no
// --expand-environment), systemd-run.fail-helpers (only the probe works).
const fakeSystemdRun = "#!/bin/sh\n" + recordCall + `printf '%s\n' "$*" >> "$d/systemd-run.log"
if [ -e "$d/systemd-run.fail" ]; then
	echo "Failed to start transient scope unit: Access denied" >&2
	exit 1
fi
while [ $# -gt 0 ]; do
	a=$1
	shift
	case $a in
	--) break ;;
	--expand-environment=*)
		if [ -e "$d/systemd-run.old" ]; then
			echo "systemd-run: unrecognized option '$a'" >&2
			exit 1
		fi
		;;
	esac
done
[ "$1" = true ] && exit 0
if [ -e "$d/systemd-run.fail-helpers" ]; then
	echo "Failed to start transient scope unit: Access denied" >&2
	exit 1
fi
exec "$@"
`

// guiSetup describes the environment made by setupGUIHelpers.
type guiSetup struct {
	state string // the fakes' records
	bin   string // the fakes ($PATH)
	home  string // $HOME
}

// calls returns how many times the fake program name ran.
func (g guiSetup) calls(t *testing.T, name string) int {
	t.Helper()
	n := 0
	for {
		if _, err := os.Stat(filepath.Join(g.state, name+"."+strconv.Itoa(n)+".argc")); err != nil {
			return n
		}
		n++
	}
}

// call returns the arguments, the environment and the working directory of call n of
// the fake program name.
func (g guiSetup) call(t *testing.T, name string, n int) (args []string, env map[string]string, pwd string) {
	t.Helper()
	prefix := filepath.Join(g.state, name+"."+strconv.Itoa(n)+".")
	args = readArgs(t, prefix)
	env = make(map[string]string)
	for _, line := range splitLines(mustRead(t, prefix+"env"), false) {
		if k, v, ok := strings.Cut(line, "="); ok && k != "" {
			env[k] = v // the last entry wins, as for exec
		}
	}
	return args, env, strings.TrimSpace(string(mustRead(t, prefix+"pwd")))
}

// stdin returns what call n of the fake program name read from its standard input.
func (g guiSetup) stdin(t *testing.T, name string, n int) string {
	t.Helper()
	return string(mustRead(t, filepath.Join(g.state, name+"."+strconv.Itoa(n)+".stdin")))
}

// scopeArgv is the systemd-run command line expected for the fake program name (with
// the options of a current systemd).
func (g guiSetup) scopeArgv(name string, args ...string) []string {
	return slices.Concat(scopeOptionSets[0], []string{"--", filepath.Join(g.bin, name)}, args)
}

// probeArgv is the command line of the first probe.
var probeArgv = []string{"--user", "--scope", "--quiet", "--collect", "--description=ChimeraLink", "--expand-environment=no", "--", "true"}

// setupGUIHelpers makes this process look like the boot-time background service while
// somebody is logged in: no display of its own, a live Wayland session published to
// the user manager (borrowed by GUI helpers), the user manager's private socket in
// XDG_RUNTIME_DIR, $HOME, and a working directory elsewhere (the USB stick ChimeraLink was
// started from). programs are installed as fakeHelper, plus fakeSystemdRun when
// withSystemdRun; systemd sets INVOCATION_ID when underSystemd.
func setupGUIHelpers(t *testing.T, programs []string, withSystemdRun, underSystemd bool) guiSetup {
	t.Helper()
	isolateSystem(t)
	noOwnDisplay(t)
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	listenUnix(t, filepath.Join(runtimeDir, "wayland-0"))
	if err := os.Mkdir(filepath.Join(runtimeDir, "systemd"), 0o755); err != nil {
		t.Fatal(err)
	}
	listenUnix(t, filepath.Join(runtimeDir, "systemd", "private"))
	fakeManager(t, "WAYLAND_DISPLAY=wayland-0\nXDG_CURRENT_DESKTOP=ubuntu:GNOME\nXDG_RUNTIME_DIR="+runtimeDir+"\n")

	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())
	if underSystemd {
		t.Setenv("INVOCATION_ID", "4d2bb6f4c9e34c1b9d0d1d2b3c4e5f60")
	}
	resetScopeProbe()
	t.Cleanup(resetScopeProbe)
	fakes := make(map[string]string)
	for _, p := range programs {
		fakes[p] = fakeHelper
	}
	if withSystemdRun {
		fakes["systemd-run"] = fakeSystemdRun
	}
	state := fakeTools(t, fakes)
	return guiSetup{state: state, bin: os.Getenv("PATH"), home: home}
}

// checkHelper checks call n of the fake program name: its arguments, the borrowed
// session environment and the home directory as working directory (also in $PWD).
func checkHelper(t *testing.T, g guiSetup, name string, n int, wantArgs ...string) {
	t.Helper()
	args, env, pwd := g.call(t, name, n)
	if !slices.Equal(args, wantArgs) {
		t.Errorf("%s argv = %q, want %q", name, args, wantArgs)
	}
	if env["WAYLAND_DISPLAY"] != "wayland-0" || env["XDG_CURRENT_DESKTOP"] != "ubuntu:GNOME" {
		t.Errorf("%s did not get the borrowed session: %v", name, env)
	}
	if pwd != g.home || env["PWD"] != g.home {
		t.Errorf("%s runs in %q (PWD %q), want the home directory %q", name, pwd, env["PWD"], g.home)
	}
}

// checkScope checks that call n of systemd-run started name with args in a scope, from
// the home directory and with the borrowed session environment.
func checkScope(t *testing.T, g guiSetup, n int, name string, args ...string) {
	t.Helper()
	checkHelper(t, g, "systemd-run", n, g.scopeArgv(name, args...)...)
}

func TestGUIHelpersInOwnScopeUnderSystemd(t *testing.T) {
	g := setupGUIHelpers(t, []string{"xdg-open", "google-chrome", "wl-copy", "wl-paste", "notify-send", "dbus-send", "zenity"}, true, true)
	file := filepath.Join(g.home, "Report.docx")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Open (POST /transfers/{id}/open): xdg-open in a scope, in the home directory, after
	// a probe of systemd-run (call 0).
	if err := OpenPath(file); err != nil {
		t.Fatal(err)
	}
	checkHelper(t, g, "systemd-run", 0, probeArgv...)
	checkScope(t, g, 1, "xdg-open", file)
	checkHelper(t, g, "xdg-open", 0, file)
	if _, env, _ := g.call(t, "xdg-open", 0); env["CHIMERALINK_FAKE_DIR"] != g.state {
		t.Error("the helper did not get this process's environment")
	}

	// Open link.
	const link = "https://example.com/a?b=c#d"
	if err := OpenURL(link); err != nil {
		t.Fatal(err)
	}
	checkScope(t, g, 2, "xdg-open", link)
	checkHelper(t, g, "xdg-open", 1, link)

	// The browser window.
	const ui = "http://127.0.0.1:47475/#code=abc"
	if err := OpenAppWindow(ui); err != nil {
		t.Fatal(err)
	}
	checkScope(t, g, 3, "google-chrome", chromiumAppArgs(ui)...)
	checkHelper(t, g, "google-chrome", 0, chromiumAppArgs(ui)...)

	// The clipboard owner (wl-copy forks a daemon that owns the selection).
	if err := CopyToClipboard("héllo ✓"); err != nil {
		t.Fatal(err)
	}
	checkScope(t, g, 4, "wl-copy")
	checkHelper(t, g, "wl-copy", 0)
	if got := g.stdin(t, "wl-copy", 0); got != "héllo ✓" {
		t.Errorf("wl-copy read %q", got)
	}

	// Short-lived helpers are started directly: notifications, Files' ShowItems over
	// D-Bus and pickers.
	if err := Notify(Notification{Title: "ChimeraLink", Body: "Hello"}); err != nil {
		t.Fatal(err)
	}
	if err := Reveal(file); err != nil {
		t.Fatal(err)
	}
	if _, err := PickFiles(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"notify-send", "dbus-send", "zenity"} {
		if g.calls(t, name) != 1 {
			t.Errorf("%s ran %d times, want 1", name, g.calls(t, name))
		}
	}
	if n := g.calls(t, "systemd-run"); n != 5 {
		t.Fatalf("systemd-run ran %d times, want 5 (one probe; not for notify-send, dbus-send or zenity)", n)
	}

	// Errors name the helper, not systemd-run.
	touch(t, g.state, "xdg-open.fail")
	err := OpenPath(file)
	if err == nil || !strings.HasPrefix(err.Error(), "xdg-open failed: ") || !strings.Contains(err.Error(), "no method available") {
		t.Fatalf("failing xdg-open in a scope: %v", err)
	}
}

func TestOpenInOwnScopeFallbacks(t *testing.T) {
	// Reveal without D-Bus falls back to opening the folder: also a long-lived helper.
	g := setupGUIHelpers(t, []string{"xdg-open"}, true, true)
	file := filepath.Join(g.home, "a.txt")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Reveal(file); err != nil {
		t.Fatal(err)
	}
	checkScope(t, g, 1, "xdg-open", g.home)
	checkHelper(t, g, "xdg-open", 0, g.home)

	// Without xdg-open: gio open, in a scope too.
	if err := os.Remove(filepath.Join(g.bin, "xdg-open")); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(filepath.Join(g.bin, "gio"), []byte(fakeHelper), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := OpenPath(file); err != nil {
		t.Fatal(err)
	}
	checkScope(t, g, 2, "gio", "open", file)
	checkHelper(t, g, "gio", 0, "open", file)
}

func TestClipboardOwnerInOwnScopeX11(t *testing.T) {
	g := setupGUIHelpers(t, []string{"xclip", "xsel"}, true, true)
	// An X11 session instead of Wayland.
	x11 := t.TempDir()
	old := x11SocketDir
	x11SocketDir = x11
	t.Cleanup(func() { x11SocketDir = old })
	listenUnix(t, filepath.Join(x11, "X7"))
	resetSessionEnv()
	fakeManager(t, "DISPLAY=:7\nXDG_CURRENT_DESKTOP=ubuntu:GNOME\n")

	if err := CopyToClipboard("x11 text"); err != nil {
		t.Fatal(err)
	}
	args := []string{"-selection", "clipboard", "-in"}
	if sr, env, _ := g.call(t, "systemd-run", 1); !slices.Equal(sr, g.scopeArgv("xclip", args...)) || env["DISPLAY"] != ":7" {
		t.Fatalf("systemd-run argv %q, env %v", sr, env)
	}
	xargs, xenv, pwd := g.call(t, "xclip", 0)
	if !slices.Equal(xargs, args) || xenv["DISPLAY"] != ":7" || pwd != g.home || g.stdin(t, "xclip", 0) != "x11 text" {
		t.Fatalf("xclip argv %q, env %v, pwd %q", xargs, xenv, pwd)
	}
	if g.calls(t, "xsel") != 0 {
		t.Fatal("xsel ran although xclip succeeded")
	}
}

func TestGUIHelpersStartedDirectly(t *testing.T) {
	programs := []string{"xdg-open", "google-chrome", "wl-copy", "wl-paste"}
	for _, tt := range []struct {
		name                         string
		withSystemdRun, underSystemd bool
		noManager                    bool
	}{
		{"not a systemd unit", true, false, false},
		{"systemd-run not installed", false, true, false},
		{"no user manager", true, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := setupGUIHelpers(t, programs, tt.withSystemdRun, tt.underSystemd)
			if tt.noManager {
				// A unit of the system manager: no user manager socket.
				if err := os.Remove(filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "systemd", "private")); err != nil {
					t.Fatal(err)
				}
			}
			file := filepath.Join(g.home, "Report.docx")
			if err := os.WriteFile(file, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := OpenPath(file); err != nil {
				t.Fatal(err)
			}
			checkHelper(t, g, "xdg-open", 0, file)
			const ui = "http://127.0.0.1:47475/#code=abc"
			if err := OpenAppWindow(ui); err != nil {
				t.Fatal(err)
			}
			checkHelper(t, g, "google-chrome", 0, chromiumAppArgs(ui)...)
			if err := CopyToClipboard("text"); err != nil {
				t.Fatal(err)
			}
			checkHelper(t, g, "wl-copy", 0)
			if n := g.calls(t, "systemd-run"); n != 0 {
				t.Fatalf("systemd-run ran %d times", n)
			}
		})
	}
}

func TestGUIHelpersWithoutHome(t *testing.T) {
	g := setupGUIHelpers(t, []string{"xdg-open", "google-chrome"}, false, false)
	t.Setenv("HOME", filepath.Join(g.home, "missing"))
	if err := OpenURL("https://example.com/"); err != nil {
		t.Fatal(err)
	}
	if _, env, pwd := g.call(t, "xdg-open", 0); pwd != "/" || env["PWD"] != "/" {
		t.Fatalf("without a home directory xdg-open runs in %q (PWD %q), want /", pwd, env["PWD"])
	}
	if err := OpenAppWindow("http://127.0.0.1:47475/"); err != nil {
		t.Fatal(err)
	}
	if _, _, pwd := g.call(t, "google-chrome", 0); pwd != "/" {
		t.Fatalf("without a home directory the browser runs in %q, want /", pwd)
	}
}

// TestScopeProbeOldSystemd: a systemd-run without --expand-environment (systemd < 254)
// fails the first probe; the second one works, and helpers use its options, still with
// the fixed description.
func TestScopeProbeOldSystemd(t *testing.T) {
	g := setupGUIHelpers(t, []string{"xdg-open", "wl-copy", "wl-paste"}, true, true)
	touch(t, g.state, "systemd-run.old")
	file := filepath.Join(g.home, "a $HOME.txt")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := OpenPath(file); err != nil {
		t.Fatal(err)
	}
	if err := CopyToClipboard("x"); err != nil {
		t.Fatal(err)
	}
	old := []string{"--user", "--scope", "--quiet", "--collect", "--description=ChimeraLink"}
	checkHelper(t, g, "systemd-run", 0, probeArgv...)
	checkHelper(t, g, "systemd-run", 1, append(slices.Clone(old), "--", "true")...)
	checkHelper(t, g, "systemd-run", 2, slices.Concat(old, []string{"--", filepath.Join(g.bin, "xdg-open"), file})...)
	checkHelper(t, g, "systemd-run", 3, slices.Concat(old, []string{"--", filepath.Join(g.bin, "wl-copy")})...)
	checkHelper(t, g, "xdg-open", 0, file)
	if n := g.calls(t, "systemd-run"); n != 4 {
		t.Fatalf("systemd-run ran %d times, want 4", n)
	}
}

// TestScopeProbeFails: systemd-run is installed and the user manager listens,
// but scopes fail (the manager refuses them, a stale socket, a systemd-run without
// --collect). The probe finds out once and the helpers start directly, as without
// systemd-run.
func TestScopeProbeFails(t *testing.T) {
	g := setupGUIHelpers(t, []string{"xdg-open", "google-chrome", "wl-copy", "wl-paste"}, true, true)
	touch(t, g.state, "systemd-run.fail")
	var logged []string
	oldLogf := logf
	logf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	t.Cleanup(func() { logf = oldLogf })

	file := filepath.Join(g.home, "Report.odt")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if err := OpenPath(file); err != nil {
			t.Fatalf("open: %v", err)
		}
		checkHelper(t, g, "xdg-open", 2*i, file)
		if err := OpenURL("https://example.com/"); err != nil {
			t.Fatalf("open link: %v", err)
		}
		checkHelper(t, g, "xdg-open", 2*i+1, "https://example.com/")
		const ui = "http://127.0.0.1:47475/#code=abc"
		if err := OpenAppWindow(ui); err != nil {
			t.Fatalf("window: %v", err)
		}
		checkHelper(t, g, "google-chrome", i, chromiumAppArgs(ui)...)
		if err := CopyToClipboard("hello there"); err != nil {
			t.Fatalf("copy: %v", err)
		}
		checkHelper(t, g, "wl-copy", i)
		if got := g.stdin(t, "wl-copy", i); got != "hello there" {
			t.Errorf("wl-copy read %q", got)
		}
	}
	// Two probes (with and without --expand-environment=no), then never again.
	if n := g.calls(t, "systemd-run"); n != 2 {
		t.Fatalf("systemd-run ran %d times, want the 2 probes only", n)
	}
	checkHelper(t, g, "systemd-run", 0, probeArgv...)
	if len(logged) != 1 || !strings.Contains(logged[0], "Access denied") || !strings.Contains(logged[0], "started directly") {
		t.Fatalf("logged %q, want one line with the reason", logged)
	}
}

// TestScopeFailureExplained: when scopes worked for the probe but fail for a helper, the
// error carries systemd-run's own message (also for the clipboard, whose helper's
// output is otherwise discarded).
func TestScopeFailureExplained(t *testing.T) {
	g := setupGUIHelpers(t, []string{"xdg-open", "wl-copy", "wl-paste"}, true, true)
	touch(t, g.state, "systemd-run.fail-helpers")
	err := CopyToClipboard("text")
	if err == nil || !strings.Contains(err.Error(), "wl-copy failed: Failed to start transient scope unit: Access denied") {
		t.Fatalf("copy = %v", err)
	}
	err = OpenPath(g.home)
	if err == nil || !strings.Contains(err.Error(), "xdg-open failed: Failed to start transient scope unit: Access denied") {
		t.Fatalf("open = %v", err)
	}
}

// TestScopeProbeOncePerProcess: concurrent first launches share one probe. (The fakes'
// numbered records are not safe for concurrent calls: this counts systemd-run's log.)
func TestScopeProbeOncePerProcess(t *testing.T) {
	g := setupGUIHelpers(t, []string{"wl-copy", "wl-paste"}, true, true)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := CopyToClipboard("x"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	lines := readLog(t, filepath.Join(g.state, "systemd-run.log"))
	probes := 0
	for _, l := range lines {
		if l == strings.Join(probeArgv, " ") {
			probes++
		}
	}
	if probes != 1 || len(lines) != 9 {
		t.Fatalf("systemd-run calls %q: want 1 probe and 8 copies", lines)
	}
}

// appLeftRunning is a fake xdg-open or browser (fakeHelper's recording) that leaves a
// program running with its stdout and stderr, like gio open starting an application
// that is not D-Bus activated, or a browser that was not running yet. The program
// writes to stderr after the helper's WaitDelay has expired and then records that it
// is still alive in <name>.alive (a write to a closed pipe would kill it with SIGPIPE).
const appLeftRunning = "#!/bin/sh\n" + recordCall + `( /bin/sleep 3; echo "app: Gtk-WARNING" >&2; echo alive > "$d/$name.alive" ) &
exit 0
`

// TestGUIHelpersLeaveProgramsRunning: Open, Open link and the window succeed at
// once when the helper leaves the application running, and the application survives
// writing to stderr; directly and in a scope.
func TestGUIHelpersLeaveProgramsRunning(t *testing.T) {
	for _, underSystemd := range []bool{false, true} {
		t.Run(fmt.Sprintf("systemd unit %v", underSystemd), func(t *testing.T) {
			g := setupGUIHelpers(t, nil, true, underSystemd)
			for _, name := range []string{"xdg-open", "google-chrome"} {
				if err := writeFileAtomic(filepath.Join(g.bin, name), []byte(appLeftRunning), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			file := filepath.Join(g.home, "Report.docx")
			if err := os.WriteFile(file, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			if err := OpenPath(file); err != nil {
				t.Fatalf("open: %v", err)
			}
			if err := OpenAppWindow("http://127.0.0.1:47475/#code=abc"); err != nil {
				t.Fatalf("window: %v", err)
			}
			if d := time.Since(start); d > 2*time.Second {
				t.Fatalf("open and window took %v: they waited for the programs left running", d)
			}
			for _, name := range []string{"xdg-open", "google-chrome"} {
				if !waitForFileFor(filepath.Join(g.state, name+".alive"), 10*time.Second) {
					t.Errorf("the program %s left running died writing to stderr", name)
				}
			}
			if n := g.calls(t, "systemd-run"); underSystemd != (n > 0) {
				t.Errorf("systemd-run ran %d times", n)
			}
		})
	}
}
