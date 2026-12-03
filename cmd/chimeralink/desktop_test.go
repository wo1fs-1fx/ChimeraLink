package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"chimeralink/internal/app"
	"chimeralink/internal/config"
	"chimeralink/internal/platform"
	"chimeralink/internal/protocol"
	"chimeralink/internal/transfer"
)

// ---- fake OS integration for the CLI ----

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

type detachCall struct {
	exe  string
	args []string
}

type fakeOS struct {
	mu            sync.Mutex
	session       bool
	windows       []string
	windowErr     error
	revealed      []string
	service       bool // installed
	active        bool
	serviceStarts []bool
	onStart       func()
	installOpts   []platform.InstallOptions
	installRes    platform.InstallResult
	installErr    error
	loginItem     bool     // ChimeraLink's login item exists (selfInstallWith adds it with Autostart and leaves it otherwise)
	loginErr      error    // makes removing the login item fail
	installSteps  []string // "login off" and "install", in order
	uninstalls    int
	detached      []detachCall
	stopped       []int
	onStop        func(pid int)
	companions    []app.CompanionOptions
	onCompanion   func(app.CompanionOptions)
	cores         []app.Options
	onCore        func(app.Options)
	lockPath      string
	location      string
	home          string
	homeErr       error
	chdirs        []string               // working directories this process moved to
	chdirErr      func(dir string) error // optional: makes chdir fail
}

// newTestCLI returns a CLI whose OS integration is fake and behaves like goos.
func newTestCLI(t *testing.T, goos string) (*cli, *syncBuf, *syncBuf, *fakeOS) {
	t.Helper()
	f := &fakeOS{
		lockPath: filepath.Join(t.TempDir(), "chimeralink-desktop.lock"),
		location: "/home/u/.local/bin/chimeralink",
		home:     "/home/u",
		installRes: platform.InstallResult{
			Installed: []string{"ChimeraLink in /home/u/.local/bin/chimeralink", "background service chimeralink.service"},
			Notes:     []string{"~/.local/bin is not in your PATH"},
			Relaunch:  "/home/u/.local/bin/chimeralink",
		},
	}
	out, errOut := &syncBuf{}, &syncBuf{}
	c := newCLI(out, errOut)
	c.sys = f.sys(goos)
	return c, out, errOut, f
}

func (f *fakeOS) sys(goos string) *cliSys {
	lock := func(fn func()) { f.mu.Lock(); defer f.mu.Unlock(); fn() }
	return &cliSys{
		goos:              goos,
		hasDesktopSession: func() (b bool) { lock(func() { b = f.session }); return },
		openAppWindow: func(u string) (err error) {
			lock(func() { f.windows = append(f.windows, u); err = f.windowErr })
			return
		},
		reveal:           func(p string) error { lock(func() { f.revealed = append(f.revealed, p) }); return nil },
		serviceInstalled: func() (b bool) { lock(func() { b = f.service }); return },
		serviceActive:    func() (b bool) { lock(func() { b = f.active }); return },
		startService: func(restart bool) error {
			var fn func()
			lock(func() { f.serviceStarts = append(f.serviceStarts, restart); fn = f.onStart })
			if fn != nil {
				fn()
			}
			return nil
		},
		installOptions: func() platform.InstallOptions { return platform.InstallOptions{Service: true, Autostart: true} },
		selfInstallWith: func(o platform.InstallOptions) (r platform.InstallResult, err error) {
			lock(func() {
				f.installOpts = append(f.installOpts, o)
				f.installSteps = append(f.installSteps, "install")
				r, err = f.installRes, f.installErr
				f.loginItem = f.loginItem || (err == nil && o.Autostart)
			})
			return
		},
		setLaunchAtLogin: func(on bool) (err error) {
			lock(func() {
				if on {
					f.installSteps = append(f.installSteps, "login on")
					f.loginItem = true
					return
				}
				f.installSteps = append(f.installSteps, "login off")
				if err = f.loginErr; err == nil {
					f.loginItem = false
				}
			})
			return
		},
		uninstall:       func() error { lock(func() { f.uninstalls++ }); return nil },
		installLocation: func() string { return f.location },
		startDetached: func(exe string, args []string) error {
			lock(func() { f.detached = append(f.detached, detachCall{exe, slices.Clone(args)}) })
			return nil
		},
		stopProcess: func(pid int) error {
			var fn func(int)
			lock(func() { f.stopped = append(f.stopped, pid); fn = f.onStop })
			if fn != nil {
				fn(pid)
			}
			return nil
		},
		desktopLockPath: func(string) string { return f.lockPath },
		runCompanion: func(ctx context.Context, o app.CompanionOptions) error {
			var fn func(app.CompanionOptions)
			lock(func() { f.companions = append(f.companions, o); fn = f.onCompanion })
			if fn != nil {
				fn(o)
			}
			return nil
		},
		runCore: func(ctx context.Context, o app.Options) error {
			var fn func(app.Options)
			lock(func() { f.cores = append(f.cores, o); fn = f.onCore })
			if fn != nil {
				fn(o)
			}
			return nil
		},
		homeDir: func() (h string, err error) { lock(func() { h, err = f.home, f.homeErr }); return },
		// Never the real os.Chdir: the tests run in one process.
		chdir: func(dir string) error {
			var fn func(string) error
			lock(func() { f.chdirs = append(f.chdirs, dir); fn = f.chdirErr })
			if fn != nil {
				return fn(dir)
			}
			return nil
		},
	}
}

// osState is a copy of what the fake OS integration recorded.
type osState struct {
	windows, revealed []string
	serviceStarts     []bool
	installOpts       []platform.InstallOptions
	loginItem         bool
	installSteps      []string
	uninstalls        int
	detached          []detachCall
	stopped           []int
	companions        []app.CompanionOptions
	cores             []app.Options
	chdirs            []string
}

func (f *fakeOS) snapshot() osState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return osState{
		windows: slices.Clone(f.windows), revealed: slices.Clone(f.revealed), serviceStarts: slices.Clone(f.serviceStarts),
		installOpts: slices.Clone(f.installOpts), loginItem: f.loginItem, installSteps: slices.Clone(f.installSteps),
		uninstalls: f.uninstalls, detached: slices.Clone(f.detached),
		stopped: slices.Clone(f.stopped), companions: slices.Clone(f.companions), cores: slices.Clone(f.cores),
		chdirs: slices.Clone(f.chdirs),
	}
}

func (f *fakeOS) set(fn func(*fakeOS)) { f.mu.Lock(); defer f.mu.Unlock(); fn(f) }

// headless marks the fake instance as a headless core (the background service).
func (fi *fakeInstance) setShell(shell string) {
	fi.mu.Lock()
	fi.state.Env.Shell = shell
	fi.mu.Unlock()
}

// uiURL is the tokenised UI address of the fake instance.
func (fi *fakeInstance) uiURL() string {
	return fmt.Sprintf("%s/#token=%s", fi.srv.URL, fi.token)
}

// windowURL is the address a launcher opens for the fake instance: whatever
// LocalClient.LaunchURL returns for it (a "#code=" address from POST
// /api/local/launch).
func (fi *fakeInstance) windowURL(t *testing.T) string {
	t.Helper()
	port := fi.srv.Listener.Addr().(*net.TCPAddr).Port
	u, err := app.NewLocalClient(port, fi.token).LaunchURL(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func writeTemp(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// ---- the Linux desktop launcher (SPEC §8.1) ----

func TestDesktopWithoutSessionPrintsStatus(t *testing.T) {
	dir := t.TempDir()
	c, out, _, f := newTestCLI(t, "linux")
	if code := c.run([]string{"--config-dir", dir}); code != exitOK {
		t.Fatalf("exit %d", code)
	}
	if s := out.String(); !strings.Contains(s, "only in a desktop session") || !strings.Contains(s, "ChimeraLink isn't running") ||
		!strings.Contains(s, "chimeralink send --to DEVICE") || !strings.Contains(s, "systemctl --user status chimeralink") {
		t.Fatalf("output = %q", s)
	}
	c, out, _, f = newTestCLI(t, "linux")
	f.set(func(f *fakeOS) { f.service = true })
	if code := c.run([]string{"--config-dir", dir, "open-url"}); code != exitOK || !strings.Contains(out.String(), "systemctl --user start chimeralink") {
		t.Fatalf("open-url without a session = %d %q", code, out.String())
	}

	fi := startFakeInstance(t, dir)
	fi.setShell("headless")
	c, out, _, f = newTestCLI(t, "linux")
	if code := c.run([]string{"--config-dir", dir, "--background"}); code != exitOK {
		t.Fatalf("exit %d", code)
	}
	if s := out.String(); !strings.Contains(s, `running in the background (pid 4242) as "Fake Mac"`) {
		t.Fatalf("output = %q", s)
	}
	if s := f.snapshot(); len(s.companions) != 0 || len(s.cores) != 0 || len(s.windows) != 0 || len(s.chdirs) != 0 {
		t.Fatalf("nothing may start without a session: %+v", s)
	}
}

// TestSendWithoutDesktopExplains: "chimeralink send PATHS" (no --to) outside a desktop
// session, typically over SSH, stages nothing and doesn't make a companion open a
// window on the console; it explains how to send directly.
func TestSendWithoutDesktopExplains(t *testing.T) {
	file := writeTemp(t, "report.pdf", "x")
	for _, running := range []bool{true, false} {
		dir := t.TempDir()
		var fi *fakeInstance
		if running {
			fi = startFakeInstance(t, dir)
			fi.setShell("headless")
		}
		c, out, errOut, f := newTestCLI(t, "linux")
		if code := c.run([]string{"--config-dir", dir, "send", file}); code != exitUsage {
			t.Fatalf("running=%v: send without a session = %d, want %d (usage)", running, code, exitUsage)
		}
		want := "chimeralink: There's no desktop here to show ChimeraLink's window. Send directly instead:\n" +
			"  chimeralink send --to DEVICE PATH...\n" +
			"List devices with: chimeralink devices\n"
		if errOut.String() != want || out.String() != "" {
			t.Fatalf("running=%v: stdout %q, stderr %q, want stderr %q", running, out.String(), errOut.String(), want)
		}
		if s := f.snapshot(); len(s.companions) != 0 || len(s.cores) != 0 || len(s.windows) != 0 {
			t.Fatalf("running=%v: nothing may start: %+v", running, s)
		}
		if fi != nil {
			if calls, staged, _, _, _ := fi.recorded(); len(staged) != 0 || fi.called("POST /api/local/show") {
				t.Fatalf("staged %v, calls %v", staged, calls)
			}
		}
	}

	// Inside a desktop session nothing changes: the items are staged and the window opens.
	dir := t.TempDir()
	fi := startFakeInstance(t, dir)
	fi.setShell("headless")
	lockPath := filepath.Join(t.TempDir(), "companion.lock")
	held, err := app.TryLockFile(lockPath) // the companion of this session
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	c, out, _, f := newTestCLI(t, "linux")
	f.set(func(f *fakeOS) { f.session, f.lockPath = true, lockPath })
	if code := c.run([]string{"--config-dir", dir, "send", file}); code != exitOK {
		t.Fatalf("send in a session = %d", code)
	}
	if _, staged, _, _, _ := fi.recorded(); len(staged) != 1 || len(f.snapshot().windows) != 1 || !strings.Contains(out.String(), "Added report.pdf") {
		t.Fatalf("staged %v, windows %v, out %q", staged, f.snapshot().windows, out.String())
	}
}

func TestDesktopAttachesCompanionToHeadlessCore(t *testing.T) {
	dir := t.TempDir()
	fi := startFakeInstance(t, dir)
	fi.setShell("headless")
	c, _, _, f := newTestCLI(t, "linux")
	f.set(func(f *fakeOS) {
		f.session = true
		f.onCompanion = func(o app.CompanionOptions) {
			pid, held := app.LockFileHolder(f.lockPath)
			if !held || pid != os.Getpid() {
				t.Errorf("desktop lock while attached: pid %d held %v", pid, held)
			}
			if o.Client == nil || o.Client.UIURL() != fi.uiURL() || o.Find == nil || o.StartCore == nil {
				t.Errorf("companion options = %+v", o)
			}
		}
	})
	if code := c.run([]string{"--config-dir", dir, "--background"}); code != exitOK {
		t.Fatalf("exit %d", code)
	}
	s := f.snapshot()
	if len(s.companions) != 1 || !s.companions[0].Background || len(s.cores) != 0 {
		t.Fatalf("companions %+v, cores %+v", s.companions, s.cores)
	}
	if _, held := app.LockFileHolder(f.lockPath); held {
		t.Fatal("desktop lock not released")
	}
	// Plain "chimeralink" and the app launcher's "open-url" open the window.
	for _, args := range [][]string{{}, {"open-url"}, {"open-url", "chimeralink://open"}} {
		c, _, _, f := newTestCLI(t, "linux")
		f.set(func(f *fakeOS) { f.session = true })
		if code := c.run(append([]string{"--config-dir", dir}, args...)); code != exitOK {
			t.Fatalf("%v: exit %d", args, code)
		}
		if s := f.snapshot(); len(s.companions) != 1 || s.companions[0].Background {
			t.Fatalf("%v: companions %+v", args, s.companions)
		}
	}
	// "send PATHS" stages first, then attaches with the window open.
	file := writeTemp(t, "b.txt", "x")
	c, out, _, f := newTestCLI(t, "linux")
	f.set(func(f *fakeOS) { f.session = true })
	if code := c.run([]string{"--config-dir", dir, "send", file}); code != exitOK {
		t.Fatalf("send: exit %d", code)
	}
	if _, staged, _, _, _ := fi.recorded(); len(staged) != 1 || staged[0][0] != file {
		t.Fatalf("staged %v", staged)
	}
	if s := f.snapshot(); len(s.companions) != 1 || s.companions[0].Background || !strings.Contains(out.String(), "Added b.txt to ChimeraLink") {
		t.Fatalf("companions %+v, out %q", s.companions, out.String())
	}
}

func TestDesktopSecondLaunchOpensWindowOnly(t *testing.T) {
	dir := t.TempDir()
	fi := startFakeInstance(t, dir)
	fi.setShell("headless")
	c, _, _, f := newTestCLI(t, "linux")
	f.set(func(f *fakeOS) { f.session = true })
	held, err := app.TryLockFile(f.lockPath) // another companion runs in this session
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	if code := c.run([]string{"--config-dir", dir}); code != exitOK {
		t.Fatalf("exit %d", code)
	}
	s := f.snapshot()
	if !slices.Equal(s.windows, []string{fi.windowURL(t)}) || len(s.companions) != 0 || len(s.cores) != 0 {
		t.Fatalf("windows %v, companions %d, cores %d", s.windows, len(s.companions), len(s.cores))
	}
	if len(s.chdirs) != 0 {
		t.Fatalf("a launcher that hands off and exits keeps its working directory: %v", s.chdirs)
	}
	if fi.called("POST /api/local/show") {
		t.Fatal("the launcher must open the window itself, not ask the headless core")
	}
	// The login item while the companion runs: nothing to do.
	c, _, _, f2 := newTestCLI(t, "linux")
	f2.set(func(o *fakeOS) { o.session, o.lockPath = true, f.lockPath })
	if code := c.run([]string{"--config-dir", dir, "--background"}); code != exitOK || len(f2.snapshot().windows) != 0 {
		t.Fatalf("--background with a companion running = %d, %v", code, f2.snapshot().windows)
	}
}

func TestDesktopRelaunchWaitsForTheOldProcess(t *testing.T) {
	dir := t.TempDir()
	fi := startFakeInstance(t, dir)
	fi.setShell("headless")
	t.Setenv(app.RelaunchEnv, "1")
	c, _, _, f := newTestCLI(t, "linux")
	f.set(func(f *fakeOS) {
		f.session = true
		f.onCompanion = func(app.CompanionOptions) {
			if os.Getenv(app.RelaunchEnv) != "" {
				t.Error("the relaunch marker must not reach processes the companion starts")
			}
		}
	})
	old, err := app.TryLockFile(f.lockPath)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(400*time.Millisecond, old.Release) // the first-run process exits
	start := time.Now()
	if code := c.run([]string{"--config-dir", dir, "--background"}); code != exitOK {
		t.Fatalf("exit %d", code)
	}
	if s := f.snapshot(); len(s.companions) != 1 || time.Since(start) < 300*time.Millisecond {
		t.Fatalf("companions %d after %v", len(s.companions), time.Since(start))
	}
}

func TestDesktopStartsInstalledService(t *testing.T) {
	dir := t.TempDir()
	fi := startFakeInstance(t, dir)
	fi.setShell("headless")
	rt := filepath.Join(dir, "runtime.json")
	if err := os.Rename(rt, rt+".later"); err != nil { // the service is stopped
		t.Fatal(err)
	}
	fi.holdCoreLock(false)
	c, _, _, f := newTestCLI(t, "linux")
	f.set(func(f *fakeOS) {
		f.session, f.service, f.active = true, true, false
		f.onStart = func() {
			time.AfterFunc(300*time.Millisecond, func() {
				fi.holdCoreLock(true)
				_ = os.Rename(rt+".later", rt)
			})
		}
	})
	if code := c.run([]string{"--config-dir", dir, "--background"}); code != exitOK {
		t.Fatalf("exit %d", code)
	}
	if s := f.snapshot(); !slices.Equal(s.serviceStarts, []bool{false}) || len(s.companions) != 1 || len(s.cores) != 0 {
		t.Fatalf("service starts %v, companions %d, cores %d", s.serviceStarts, len(s.companions), len(s.cores))
	}
}

func TestDesktopFallsBackToSingleProcessApp(t *testing.T) {
	dir := t.TempDir()
	file := writeTemp(t, "c.txt", "x")
	c, _, _, f := newTestCLI(t, "linux")
	f.set(func(f *fakeOS) {
		f.session = true
		f.onCore = func(o app.Options) {
			if _, held := app.LockFileHolder(f.lockPath); !held {
				t.Error("the single-process app must hold the desktop lock")
			}
		}
	})
	start := time.Now()
	if code := c.run([]string{"--config-dir", dir, "send", file}); code != exitOK {
		t.Fatalf("exit %d", code)
	}
	s := f.snapshot()
	if len(s.cores) != 1 || s.cores[0].Mode != app.ModeBrowser || !slices.Equal(s.cores[0].Stage, []string{file}) ||
		s.cores[0].ConfigDir != dir || len(s.companions) != 0 || len(s.serviceStarts) != 0 {
		t.Fatalf("cores %+v, companions %d, service starts %v", s.cores, len(s.companions), s.serviceStarts)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("waited %v although nothing was starting", took)
	}
}

func TestDesktopHandsOffToCoreWithOwnIcon(t *testing.T) {
	dir := t.TempDir()
	fi := startFakeInstance(t, dir)
	fi.setShell("browser") // e.g. "chimeralink serve" in a terminal
	c, _, _, f := newTestCLI(t, "linux")
	f.set(func(f *fakeOS) { f.session = true })
	if code := c.run([]string{"--config-dir", dir}); code != exitOK {
		t.Fatalf("exit %d", code)
	}
	if s := f.snapshot(); len(s.companions) != 0 || !slices.Equal(s.windows, []string{fi.windowURL(t)}) {
		t.Fatalf("companions %d, windows %v", len(s.companions), s.windows)
	}
}

// ---- the launcher's window rule (SPEC §8.4) ----

func TestLauncherOpensWindowItself(t *testing.T) {
	dir := t.TempDir()
	fi := startFakeInstance(t, dir)
	countShow := func() int {
		calls, _, _, _, _ := fi.recorded()
		return strings.Count(strings.Join(calls, ","), "POST /api/local/show")
	}
	for _, tc := range []struct {
		goos      string
		session   bool
		windowErr error
		window    bool // opened by the launcher
		show      bool // POST /show
	}{
		{"windows", true, nil, true, false},
		{"linux", true, nil, true, false},
		{"linux", true, errors.New("no browser"), true, true},
		{"linux", false, nil, false, true},
		{"darwin", true, nil, false, true},
	} {
		c, _, _, f := newTestCLI(t, tc.goos)
		f.set(func(f *fakeOS) { f.session, f.windowErr = tc.session, tc.windowErr })
		before := countShow()
		if code := c.run([]string{"--config-dir", dir, "open"}); code != exitOK {
			t.Fatalf("%+v: exit %d", tc, code)
		}
		if got := len(f.snapshot().windows) == 1; got != tc.window {
			t.Errorf("%+v: window opened = %v", tc, got)
		}
		if got := countShow() > before; got != tc.show {
			t.Errorf("%+v: POST /show = %v", tc, got)
		}
	}
	// Plain "chimeralink" on Windows next to a running app: the window is opened directly.
	c, _, _, f := newTestCLI(t, "windows")
	f.set(func(f *fakeOS) { f.session = true })
	before := countShow()
	if code := c.run([]string{"--config-dir", dir}); code != exitOK || len(f.snapshot().windows) != 1 || countShow() != before {
		t.Fatalf("windows launcher = %d, windows %v", code, f.snapshot().windows)
	}
}

func TestOpenURLRevealHere(t *testing.T) {
	dir := t.TempDir()
	fi := startFakeInstance(t, dir)
	saved := writeTemp(t, "photo.jpg", "x")
	id := strings.Repeat("ab", 16)
	fi.mu.Lock()
	fi.state.Transfers = []transfer.Snapshot{{ID: id, Direction: transfer.Incoming, State: transfer.StateDone, SavedPaths: []string{saved}}}
	fi.mu.Unlock()
	c, _, _, f := newTestCLI(t, "linux")
	f.set(func(f *fakeOS) { f.session = true })
	if code := c.run([]string{"--config-dir", dir, "open-url", "chimeralink://reveal/" + id}); code != exitOK {
		t.Fatalf("exit %d", code)
	}
	if s := f.snapshot(); !slices.Equal(s.revealed, []string{saved}) || fi.called("POST /api/local/transfers/"+id+"/reveal") {
		calls, _, _, _, _ := fi.recorded()
		t.Fatalf("revealed %v, calls %v", s.revealed, calls)
	}
}

// ---- config ----

func TestConfigCommandWithoutRunningCore(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "chimeralink")
	code, out, errOut := runCLI(t, "--config-dir", dir, "config")
	if code != exitOK {
		t.Fatalf("config = %d %q", code, errOut)
	}
	for _, k := range []string{"device_name", "download_dir", "receive_mode", "auto_accept_trusted", "copy_text_to_clipboard", "open_window_on_request", "notifications"} {
		if !strings.Contains(out, k) {
			t.Errorf("config lacks %s:\n%s", k, out)
		}
	}
	if !strings.Contains(out, "receive_mode             everyone") || !strings.Contains(out, "notifications            true") {
		t.Fatalf("defaults:\n%s", out)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("reading the settings created %s (%v)", dir, err)
	}

	code, out, errOut = runCLI(t, "--config-dir", dir, "config", "set", "device_name", "Linux", "AI", "box")
	if code != exitOK || !strings.HasPrefix(out, "device_name = Linux AI box (saved") {
		t.Fatalf("set device_name = %d %q %q", code, out, errOut)
	}
	for _, tc := range []struct{ key, value, want string }{
		{"notifications", "off", "false"},
		{"auto_accept_trusted", "YES", "true"},
		{"auto_accept_trusted", "no", "false"},
		{"copy_text_to_clipboard", "0", "false"},
		{"open_window_on_request", "On", "true"},
		{"receive_mode", "Trusted", "trusted"},
	} {
		if code, _, errOut := runCLI(t, "--config-dir", dir, "config", "set", tc.key, tc.value); code != exitOK {
			t.Fatalf("set %s %s = %d %q", tc.key, tc.value, code, errOut)
		}
		if code, out, _ := runCLI(t, "--config-dir", dir, "config", "get", tc.key); code != exitOK || out != tc.want+"\n" {
			t.Fatalf("get %s = %d %q, want %q", tc.key, code, out, tc.want)
		}
	}
	if _, out, _ := runCLI(t, "--config-dir", dir, "config", "get", "device_name"); out != "Linux AI box\n" {
		t.Fatalf("device_name = %q", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "runtime.json")); !os.IsNotExist(err) {
		t.Fatal("config must not start a core")
	}

	// Relative folders are resolved where the command runs.
	cwd := t.TempDir()
	t.Chdir(cwd)
	if code, out, errOut := runCLI(t, "--config-dir", dir, "config", "set", "download_dir", "Inbox"); code != exitOK || !strings.Contains(out, filepath.Join(cwd, "Inbox")) {
		t.Fatalf("set download_dir = %d %q %q", code, out, errOut)
	}
	if fi, err := os.Stat(filepath.Join(cwd, "Inbox")); err != nil || !fi.IsDir() {
		t.Fatalf("download folder not created: %v", err)
	}

	for _, args := range [][]string{
		{"config", "set", "notifications", "maybe"},
		{"config", "set", "receive_mode", "sometimes"},
		{"config", "set", "colour", "blue"},
		{"config", "get", "colour"},
		{"config", "get"},
		{"config", "set", "device_name"},
		{"config", "frobnicate"},
	} {
		if code, _, errOut := runCLI(t, append([]string{"--config-dir", dir}, args...)...); code != exitUsage || errOut == "" {
			t.Errorf("%v = %d %q, want a usage error", args, code, errOut)
		}
	}
}

func TestConfigSetWaitsForStartingCore(t *testing.T) {
	old := coreStartWait
	coreStartWait = 400 * time.Millisecond
	t.Cleanup(func() { coreStartWait = old })
	dir := t.TempDir()
	lock, err := app.TryLockFile(filepath.Join(dir, "core.lock")) // a core that doesn't answer yet
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	code, _, errOut := runCLI(t, "--config-dir", dir, "config", "set", "device_name", "X")
	if code != exitFail || !strings.Contains(errOut, "is starting or stopping") {
		t.Fatalf("config set = %d %q", code, errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "config.json")); !os.IsNotExist(err) {
		t.Fatal("config.json was written while a core held the lock")
	}
}

func TestConfigCommandWithRunningCore(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a core")
	}
	dir := t.TempDir()
	a, err := app.New(app.Options{
		ConfigDir: dir, Mode: app.ModeHeadless, Port: freePort(t), UIPort: app.AnyPort, Name: "Before",
		DownloadDir: filepath.Join(t.TempDir(), "dl"),
		Loopback:    true, NoMulticast: true, NoBroadcast: true, NoAutoScan: true,
		Stdout: io.Discard, Stderr: io.Discard,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if code, out, errOut := runCLI(t, "--config-dir", dir, "config", "set", "device_name", "ubuntu"); code != exitOK || out != "device_name = ubuntu\n" {
		t.Fatalf("set = %d %q %q", code, out, errOut)
	}
	if st := a.State(); st.Self.Name != "ubuntu" || st.Settings.DeviceName != "ubuntu" {
		t.Fatalf("the running core did not change: %+v", st.Settings)
	}
	if code, _, errOut := runCLI(t, "--config-dir", dir, "config", "set", "notifications", "no"); code != exitOK || a.State().Settings.Notifications {
		t.Fatalf("set notifications = %d %q", code, errOut)
	}
	if code, out, _ := runCLI(t, "--config-dir", dir, "config", "get", "device_name"); code != exitOK || out != "ubuntu\n" {
		t.Fatalf("get = %d %q", code, out)
	}
	if code, out, _ := runCLI(t, "--config-dir", dir, "config"); code != exitOK || !strings.Contains(out, "notifications            false") {
		t.Fatalf("list = %d %q", code, out)
	}
	cwd := t.TempDir()
	t.Chdir(cwd)
	if code, _, errOut := runCLI(t, "--config-dir", dir, "config", "set", "download_dir", "received"); code != exitOK {
		t.Fatalf("set download_dir = %d %q", code, errOut)
	}
	if got := a.State().Settings.DownloadDir; got != filepath.Join(cwd, "received") {
		t.Fatalf("download_dir = %q (relative paths must be resolved by the CLI)", got)
	}
	if code, _, errOut := runCLI(t, "--config-dir", dir, "config", "set", "device_name", strings.Repeat("x", 80)); code != exitFail || !strings.Contains(errOut, "too long") {
		t.Fatalf("invalid name = %d %q", code, errOut)
	}
}

// ---- paths, progress, install ----

func TestRelativePathsAreMadeAbsoluteBeforeHandoff(t *testing.T) {
	dir := t.TempDir()
	fi := startFakeInstance(t, dir)
	cwd := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cwd, "Photos"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	want := []string{filepath.Join(cwd, "notes.txt"), filepath.Join(cwd, "Photos")}
	if code, _, errOut := runCLI(t, "--config-dir", dir, "send", "notes.txt", "./Photos/"); code != exitOK {
		t.Fatalf("send = %d %q", code, errOut)
	}
	// Files given to the executable directly ("Open with"): the same.
	if code, _, errOut := runCLI(t, "--config-dir", dir, "notes.txt", "Photos"); code != exitOK {
		t.Fatalf("dropped files = %d %q", code, errOut)
	}
	id := strings.Repeat("ef", 16)
	done, _ := json.Marshal(transfer.Snapshot{ID: id, Direction: transfer.Outgoing, State: transfer.StateDone, Peer: transfer.PeerRef{Name: "Gaming PC"}, Items: []protocol.ItemSummary{{Name: "notes.txt", Files: 1}}})
	fi.mu.Lock()
	fi.after = []string{"event: transfer\ndata: " + string(done) + "\n\n"}
	fi.mu.Unlock()
	if code, _, errOut := runCLI(t, "--config-dir", dir, "send", "--to", "gaming", "notes.txt", "Photos"); code != exitOK {
		t.Fatalf("send --to = %d %q", code, errOut)
	}
	_, staged, sent, _, _ := fi.recorded()
	if len(staged) != 2 || !slices.Equal(staged[0], want) || !slices.Equal(staged[1], want) {
		t.Fatalf("staged = %v, want %v", staged, want)
	}
	if len(sent) != 1 || !slices.Equal(sent[0].Paths, want) {
		t.Fatalf("sent = %+v", sent)
	}
}

func TestProgressWithoutTerminal(t *testing.T) {
	var buf bytes.Buffer
	p := newProgress(&buf, false)
	ref := transfer.PeerRef{Name: "ubuntu"}
	items := []protocol.ItemSummary{{Name: "big.iso", Files: 1, Size: 100}}
	steps := []transfer.Snapshot{
		{State: transfer.StatePreparing, Peer: ref, Items: []protocol.ItemSummary{}},
		{State: transfer.StatePreparing, Peer: ref, Items: items, FileCount: 1},
		{State: transfer.StateWaiting, Peer: ref, Items: items},
		{State: transfer.StateWaiting, Peer: ref, Items: items, VerifyCode: "482 913"},
		{State: transfer.StateWaiting, Peer: ref, Items: items, VerifyCode: "482 913"},
		{State: transfer.StateTransferring, Peer: ref, Items: items, DoneBytes: 10, TotalBytes: 100},
		{State: transfer.StateTransferring, Peer: ref, Items: items, DoneBytes: 50, TotalBytes: 100, BytesPerSec: 1e6},
		{State: transfer.StateTransferring, Peer: ref, Items: items, DoneBytes: 99, TotalBytes: 100},
		{State: transfer.StateDone, Peer: ref, Items: items, DoneBytes: 100, TotalBytes: 100},
	}
	for _, s := range steps {
		p.update(s)
	}
	p.finish()
	// The verification code arrives while waiting: it gets its own line, once.
	want := "Preparing...\nWaiting for ubuntu to accept big.iso...\n" +
		"Waiting for ubuntu to accept big.iso... (verification code 482 913)\nSending big.iso to ubuntu...\n"
	if buf.String() != want {
		t.Fatalf("output:\n%s\nwant:\n%s", buf.String(), want)
	}
	if strings.Contains(buf.String(), "0 files") || strings.Contains(buf.String(), "\r") {
		t.Fatal("no counters or carriage returns without a terminal")
	}
	if got := progressLine(transfer.Snapshot{State: transfer.StatePreparing, Items: items, FileCount: 1}, true); got != "Preparing big.iso..." {
		t.Fatalf("preparing with items = %q", got)
	}
}

func TestInstallReplacesTheCompanion(t *testing.T) {
	dir := t.TempDir()
	c, out, errOut, f := newTestCLI(t, "linux")
	old, err := app.TryLockFile(f.lockPath) // the old companion
	if err != nil {
		t.Fatal(err)
	}
	const oldPID = 999999
	if err := os.WriteFile(f.lockPath, []byte(fmt.Sprintf("%d\n", oldPID)), 0o600); err != nil {
		t.Fatal(err)
	}
	f.set(func(f *fakeOS) {
		f.session = true
		f.onStop = func(int) { old.Release() } // it quits on SIGTERM
	})
	if code := c.run([]string{"--config-dir", dir, "install", "--no-autostart"}); code != exitOK {
		t.Fatalf("install = %d %q", code, errOut.String())
	}
	s := f.snapshot()
	if !slices.Equal(s.installOpts, []platform.InstallOptions{{Service: true, Autostart: false}}) {
		t.Fatalf("install options = %+v", s.installOpts)
	}
	if !slices.Equal(s.stopped, []int{oldPID}) {
		t.Fatalf("stopped = %v", s.stopped)
	}
	if len(s.detached) != 1 || s.detached[0].exe != "/home/u/.local/bin/chimeralink" || !slices.Equal(s.detached[0].args, []string{"--background"}) {
		t.Fatalf("started = %+v", s.detached)
	}
	o := out.String()
	for _, want := range []string{"Installed:\n  - ChimeraLink in /home/u/.local/bin/chimeralink\n  - background service chimeralink.service\n", "Notes:\n  - ~/.local/bin is not in your PATH\n", "Started the ChimeraLink tray icon"} {
		if !strings.Contains(o, want) {
			t.Errorf("summary lacks %q:\n%s", want, o)
		}
	}

	// Without a desktop: no icon is started; --no-service is passed on.
	c, out, _, f = newTestCLI(t, "linux")
	if code := c.run([]string{"--config-dir", dir, "install", "--no-service"}); code != exitOK {
		t.Fatalf("install = %d", code)
	}
	if s := f.snapshot(); !slices.Equal(s.installOpts, []platform.InstallOptions{{Service: false, Autostart: true}}) || len(s.detached) != 0 || len(s.stopped) != 0 {
		t.Fatalf("headless install: %+v", s)
	}
	if !strings.Contains(out.String(), "serve --headless") {
		t.Fatalf("output = %q", out.String())
	}

	// macOS.
	c, _, errOut, f = newTestCLI(t, "darwin")
	f.set(func(f *fakeOS) { f.installErr = platform.ErrUnsupported })
	if code := c.run([]string{"--config-dir", dir, "install"}); code != exitFail || !strings.Contains(errOut.String(), "dragging ChimeraLink.app") {
		t.Fatalf("macOS install = %d %q", code, errOut.String())
	}
}

func TestUninstallStopsTheCompanion(t *testing.T) {
	dir := t.TempDir()
	c, out, _, f := newTestCLI(t, "linux")
	old, err := app.TryLockFile(f.lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.lockPath, []byte("888888\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.set(func(f *fakeOS) { f.onStop = func(int) { old.Release() } })
	if code := c.run([]string{"--config-dir", dir, "uninstall"}); code != exitOK {
		t.Fatalf("uninstall = %d", code)
	}
	if s := f.snapshot(); !slices.Equal(s.stopped, []int{888888}) || s.uninstalls != 1 {
		t.Fatalf("stopped %v, uninstalls %d", s.stopped, s.uninstalls)
	}
	if !strings.Contains(out.String(), "settings and received files were kept") {
		t.Fatalf("output = %q", out.String())
	}
	// Our own PID in the lock file (we are the companion) is never signalled.
	c, _, _, f = newTestCLI(t, "linux")
	mine, err := app.TryLockFile(f.lockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer mine.Release()
	if code := c.run([]string{"--config-dir", dir, "uninstall"}); code != exitOK || len(f.snapshot().stopped) != 0 {
		t.Fatalf("uninstall = %d, stopped %v", code, f.snapshot().stopped)
	}
}

// ---- the working directory of long-lived processes ----

// TestLongLivedProcessesLeaveTheWorkingDirectory: the desktop companion and cores
// that run in the CLI's own process move to the home directory once every path
// argument is absolute, so the folder they were started from (a USB stick, a network
// share) isn't kept busy until logout. Commands that hand off and exit stay put.
func TestLongLivedProcessesLeaveTheWorkingDirectory(t *testing.T) {
	cwd := t.TempDir() // e.g. /media/u/STICK/Photos
	t.Chdir(cwd)
	if err := os.WriteFile(filepath.Join(cwd, "a.jpg"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	movedBefore := func(f *fakeOS, what string) {
		if s := f.snapshot(); !slices.Equal(s.chdirs, []string{"/home/u"}) {
			t.Errorf("%s runs in the launching folder: chdirs %v", what, s.chdirs)
		}
	}

	// Files' "Send with ChimeraLink" while no companion runs: this process stages the
	// item (its path resolved in the launching folder) and becomes the companion.
	dir := t.TempDir()
	fi := startFakeInstance(t, dir)
	fi.setShell("headless")
	c, _, _, f := newTestCLI(t, "linux")
	f.set(func(o *fakeOS) {
		o.session = true
		o.onCompanion = func(app.CompanionOptions) { movedBefore(f, "the companion") }
	})
	if code := c.run([]string{"--config-dir", dir, "send", "a.jpg"}); code != exitOK || len(f.snapshot().companions) != 1 {
		t.Fatalf("send = %d, companions %d", code, len(f.snapshot().companions))
	}
	if _, staged, _, _, _ := fi.recorded(); len(staged) != 1 || !slices.Equal(staged[0], []string{filepath.Join(cwd, "a.jpg")}) {
		t.Fatalf("staged %v", staged)
	}

	// A core in this process: the single-process app (no core, no service), the
	// login item's "--background" and the serve modes.
	for _, args := range [][]string{{"--background"}, {"send", "a.jpg"}, {"serve", "--headless"}, {"serve"}} {
		c, _, errOut, f := newTestCLI(t, "linux")
		f.set(func(o *fakeOS) {
			o.session = true
			o.onCore = func(app.Options) { movedBefore(f, fmt.Sprint(args)) }
		})
		if code := c.run(append([]string{"--config-dir", t.TempDir()}, args...)); code != exitOK || len(f.snapshot().cores) != 1 {
			t.Fatalf("%v = %d %q, cores %d", args, code, errOut.String(), len(f.snapshot().cores))
		}
		if args[0] == "send" && !slices.Equal(f.snapshot().cores[0].Stage, []string{filepath.Join(cwd, "a.jpg")}) {
			t.Fatalf("stage %v", f.snapshot().cores[0].Stage)
		}
	}

	// No home directory, or it can't be entered: "/".
	c, _, _, f = newTestCLI(t, "linux")
	f.set(func(o *fakeOS) { o.homeErr = errors.New("$HOME is not set") })
	if code := c.run([]string{"--config-dir", t.TempDir(), "serve", "--headless"}); code != exitOK || !slices.Equal(f.snapshot().chdirs, []string{"/"}) {
		t.Fatalf("no home: %d, chdirs %v", code, f.snapshot().chdirs)
	}
	c, _, _, f = newTestCLI(t, "linux")
	f.set(func(o *fakeOS) {
		o.chdirErr = func(d string) error {
			if d == "/home/u" {
				return errors.New("no such directory")
			}
			return nil
		}
	})
	if code := c.run([]string{"--config-dir", t.TempDir(), "serve", "--headless"}); code != exitOK || !slices.Equal(f.snapshot().chdirs, []string{"/home/u", "/"}) {
		t.Fatalf("home gone: %d, chdirs %v", code, f.snapshot().chdirs)
	}

	// A relative CHIMERALINK_HOME keeps naming the same folder for what the core starts.
	t.Setenv("CHIMERALINK_HOME", "cfg")
	var env string
	c, _, _, f = newTestCLI(t, "linux")
	f.set(func(o *fakeOS) { o.onCore = func(app.Options) { env = os.Getenv("CHIMERALINK_HOME") } })
	if code := c.run([]string{"serve", "--headless"}); code != exitOK {
		t.Fatalf("serve = %d", code)
	}
	if want := filepath.Join(cwd, "cfg"); env != want || f.snapshot().cores[0].ConfigDir != want {
		t.Fatalf("CHIMERALINK_HOME %q, config dir %q, want %q", env, f.snapshot().cores[0].ConfigDir, want)
	}

	// Short-lived commands keep their folder.
	id := strings.Repeat("ef", 16)
	done, _ := json.Marshal(transfer.Snapshot{ID: id, Direction: transfer.Outgoing, State: transfer.StateDone, Peer: transfer.PeerRef{Name: "Gaming PC"}})
	fi.mu.Lock()
	fi.after = []string{"event: transfer\ndata: " + string(done) + "\n\n"}
	fi.mu.Unlock()
	for _, args := range [][]string{{"open"}, {"status"}, {"send", "--to", "4F2A-9C1B", "a.jpg"}} {
		c, _, errOut, f := newTestCLI(t, "linux")
		f.set(func(o *fakeOS) { o.session = true })
		if code := c.run(append([]string{"--config-dir", dir}, args...)); code != exitOK || len(f.snapshot().chdirs) != 0 {
			t.Fatalf("%v = %d %q, chdirs %v", args, code, errOut.String(), f.snapshot().chdirs)
		}
	}
}

// ---- opening the window ----

// fakeWindowClient stands in for the running core in showWindow.
type fakeWindowClient struct {
	url             string
	err             error
	launches, shows int
}

func (w *fakeWindowClient) LaunchURL(context.Context) (string, error) {
	w.launches++
	return w.url, w.err
}

func (w *fakeWindowClient) Show(context.Context) error {
	w.shows++
	return nil
}

// TestShowWindowUsesLaunchURL: a launcher opens the window with the single-use
// address the core hands out (LocalClient.LaunchURL), never with the UI token (every
// local user can read a browser's command line), and asks the core to show the
// window when that doesn't work.
func TestShowWindowUsesLaunchURL(t *testing.T) {
	const launch = "http://127.0.0.1:47475/#code=" + fakeLaunchCode
	ctx := context.Background()

	c, _, _, f := newTestCLI(t, "linux")
	f.set(func(o *fakeOS) { o.session = true })
	w := &fakeWindowClient{url: launch}
	if err := c.showWindow(ctx, w); err != nil || w.launches != 1 || w.shows != 0 || !slices.Equal(f.snapshot().windows, []string{launch}) {
		t.Fatalf("err %v, launches %d, shows %d, windows %v", err, w.launches, w.shows, f.snapshot().windows)
	}

	// No launch address (e.g. an older core): the core shows its window.
	c, _, _, f = newTestCLI(t, "windows")
	f.set(func(o *fakeOS) { o.session = true })
	w = &fakeWindowClient{err: &app.APIError{Status: 404, Message: "404 Not Found"}}
	if err := c.showWindow(ctx, w); err != nil || w.shows != 1 || len(f.snapshot().windows) != 0 {
		t.Fatalf("err %v, shows %d, windows %v", err, w.shows, f.snapshot().windows)
	}

	// The browser fails: the core is asked, and the address stays out of the log.
	c, _, errOut, f := newTestCLI(t, "linux")
	c.verbose = true
	f.set(func(o *fakeOS) {
		o.session = true
		o.windowErr = fmt.Errorf("google-chrome exited with status 1: can't open %s", launch)
	})
	w = &fakeWindowClient{url: launch}
	if err := c.showWindow(ctx, w); err != nil || w.shows != 1 {
		t.Fatalf("err %v, shows %d", err, w.shows)
	}
	if s := errOut.String(); !strings.Contains(s, "couldn't open the window") || strings.Contains(s, fakeLaunchCode) || strings.Contains(s, "#code") {
		t.Fatalf("stderr = %q", s)
	}

	// macOS (the shell owns the window) and no desktop session: no launch code.
	for _, tc := range []struct {
		goos    string
		session bool
	}{{"darwin", true}, {"linux", false}} {
		c, _, _, f := newTestCLI(t, tc.goos)
		f.set(func(o *fakeOS) { o.session = tc.session })
		w := &fakeWindowClient{url: launch}
		if err := c.showWindow(ctx, w); err != nil || w.launches != 0 || w.shows != 1 || len(f.snapshot().windows) != 0 {
			t.Fatalf("%+v: err %v, launches %d, shows %d, windows %v", tc, err, w.launches, w.shows, f.snapshot().windows)
		}
	}

	// Against a running core, "chimeralink open" opens what LaunchURL returns for it.
	dir := t.TempDir()
	fi := startFakeInstance(t, dir)
	c, _, _, f = newTestCLI(t, "linux")
	f.set(func(o *fakeOS) { o.session = true })
	if code := c.run([]string{"--config-dir", dir, "open"}); code != exitOK || !slices.Equal(f.snapshot().windows, []string{fi.windowURL(t)}) {
		t.Fatalf("open = %d, windows %v", code, f.snapshot().windows)
	}
}

// ---- the login item on install and update ----

// TestInstallKeepsTheLoginOptOut: "chimeralink install", which is also how ChimeraLink is
// updated, adds the login item unless the user turned "Open ChimeraLink when I log in"
// off after the first run; --autostart forces it and --no-autostart skips it.
func TestInstallKeepsTheLoginOptOut(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := filepath.Join(home, ".config", "chimeralink")
	t.Setenv("CHIMERALINK_HOME", cfg)
	save := func(firstRunDone, launchAtLogin bool) {
		t.Helper()
		defaults := config.Defaults()
		defaults.DeviceName, defaults.DownloadDir = "ubuntu", filepath.Join(home, "Downloads")
		st, err := config.Open(cfg, defaults)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.Update(func(s *config.Settings) { s.FirstRunDone, s.LaunchAtLogin = firstRunDone, launchAtLogin }); err != nil {
			t.Fatal(err)
		}
	}
	const keptOff = "\"Open ChimeraLink when I log in\" stays off, as you chose. To turn it on, use ChimeraLink's settings or run: chimeralink install --autostart\n"
	for _, tc := range []struct {
		name                        string
		config, firstRun, atLogin   bool // config: config.json exists
		args                        []string
		wantAutostart, wantKeptLine bool
	}{
		{name: "first install", wantAutostart: true},
		{name: "opted out", config: true, firstRun: true, args: nil, wantKeptLine: true},
		{name: "opted out, --autostart", config: true, firstRun: true, args: []string{"--autostart"}, wantAutostart: true},
		{name: "opted out, --no-autostart", config: true, firstRun: true, args: []string{"--no-autostart"}},
		{name: "opted out, --no-service", config: true, firstRun: true, args: []string{"--no-service"}, wantKeptLine: true},
		{name: "on", config: true, firstRun: true, atLogin: true, wantAutostart: true},
		{name: "first run not done", config: true, wantAutostart: true},
		{name: "on, --no-autostart", config: true, firstRun: true, atLogin: true, args: []string{"--no-autostart"}},
	} {
		if err := os.RemoveAll(cfg); err != nil {
			t.Fatal(err)
		}
		if tc.config {
			save(tc.firstRun, tc.atLogin)
		}
		c, out, errOut, f := newTestCLI(t, "linux")
		if code := c.run(append([]string{"install"}, tc.args...)); code != exitOK {
			t.Fatalf("%s: install = %d %q", tc.name, code, errOut.String())
		}
		opts := f.snapshot().installOpts
		wantService := !slices.Contains(tc.args, "--no-service")
		if len(opts) != 1 || opts[0].Autostart != tc.wantAutostart || opts[0].Service != wantService {
			t.Errorf("%s: install options %+v, want autostart %v", tc.name, opts, tc.wantAutostart)
		}
		if got := strings.Contains(out.String(), keptOff); got != tc.wantKeptLine {
			t.Errorf("%s: output says it stays off = %v:\n%s", tc.name, got, out.String())
		}
	}
	if _, err := os.Stat(filepath.Join(cfg, "runtime.json")); !os.IsNotExist(err) {
		t.Fatal("install must not start a core to read the settings")
	}

	c, _, errOut, f := newTestCLI(t, "linux")
	if code := c.run([]string{"install", "--autostart", "--no-autostart"}); code != exitUsage || len(f.snapshot().installOpts) != 0 || !strings.Contains(errOut.String(), "can't be combined") {
		t.Fatalf("both flags = %d %q", code, errOut.String())
	}
	if _, out, _ := runCLI(t, "help"); !strings.Contains(out, "chimeralink install [--no-service] [--no-autostart | --autostart]") || !strings.Contains(out, "--autostart") {
		t.Fatalf("help = %q", out)
	}
}

// saveTestSettings writes config.json in cfg with the given first-run and
// launch-at-login flags.
func saveTestSettings(t *testing.T, cfg, home string, firstRunDone, launchAtLogin bool) {
	t.Helper()
	defaults := config.Defaults()
	defaults.DeviceName, defaults.DownloadDir = "ubuntu", filepath.Join(home, "Downloads")
	st, err := config.Open(cfg, defaults)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Update(func(s *config.Settings) { s.FirstRunDone, s.LaunchAtLogin = firstRunDone, launchAtLogin }); err != nil {
		t.Fatal(err)
	}
}

// TestInstallRemovesTheLoginItemWhenOff: when the choice is off, by the
// opt-out an update keeps or by --no-autostart, no login item remains after "chimeralink
// install". An existing one (left by an older version, or added by hand) is removed
// before the install (re)starts the background service, whose core would otherwise
// turn the setting back on; --no-autostart also turns the setting off, or the next
// core would add the item again; and "stays off" is said only when no item is left.
func TestInstallRemovesTheLoginItemWhenOff(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := filepath.Join(home, ".config", "chimeralink")
	t.Setenv("CHIMERALINK_HOME", cfg)
	const (
		keptOff    = "\"Open ChimeraLink when I log in\" stays off, as you chose. To turn it on, use ChimeraLink's settings or run: chimeralink install --autostart\n"
		cantRemove = "chimeralink: couldn't remove ChimeraLink's login item, so it may still start when you log in: permission denied\n"
	)
	denied := errors.New("permission denied")
	offFirst, installOnly := []string{"login off", "install"}, []string{"install"}
	for _, tc := range []struct {
		name                      string
		goos                      string
		config, firstRun, atLogin bool // config.json exists, with these flags
		item                      bool // a login item exists before
		loginErr, installErr      error
		args                      []string
		steps                     []string
		wantCode                  int
		wantItem, wantOn          bool // afterwards: the login item, launch_at_login
		wantKeptLine              bool
		wantErr                   string // all of stderr
	}{
		{name: "opted out, an item is left", goos: "linux", config: true, firstRun: true, item: true, steps: offFirst, wantKeptLine: true},
		{name: "opted out", goos: "linux", config: true, firstRun: true, steps: offFirst, wantKeptLine: true},
		{name: "opted out, the item can't be removed", goos: "linux", config: true, firstRun: true, item: true, loginErr: denied, steps: offFirst, wantItem: true, wantErr: cantRemove},
		{name: "--no-autostart, on", goos: "linux", config: true, firstRun: true, atLogin: true, item: true, args: []string{"--no-autostart"}, steps: offFirst},
		{name: "--no-autostart, setup not done", goos: "linux", config: true, atLogin: true, item: true, args: []string{"--no-autostart"}, steps: offFirst},
		{name: "--no-autostart, first install", goos: "linux", args: []string{"--no-autostart"}, steps: offFirst},
		{name: "--no-autostart, the item can't be removed", goos: "linux", config: true, firstRun: true, atLogin: true, item: true, loginErr: denied, args: []string{"--no-autostart"}, steps: offFirst, wantItem: true, wantErr: cantRemove},
		{name: "Windows, --no-autostart", goos: "windows", config: true, firstRun: true, atLogin: true, item: true, args: []string{"--no-autostart"}, steps: offFirst},
		{name: "Windows, opted out", goos: "windows", config: true, firstRun: true, item: true, steps: offFirst, wantKeptLine: true},
		{name: "--autostart", goos: "linux", config: true, firstRun: true, args: []string{"--autostart"}, steps: installOnly, wantItem: true},
		{name: "on", goos: "linux", config: true, firstRun: true, atLogin: true, item: true, steps: installOnly, wantItem: true, wantOn: true},
		{name: "macOS changes nothing", goos: "darwin", config: true, firstRun: true, atLogin: true, item: true, installErr: platform.ErrUnsupported,
			args: []string{"--no-autostart"}, steps: installOnly, wantCode: exitFail, wantItem: true, wantOn: true,
			wantErr: "chimeralink: on macOS, install ChimeraLink by dragging ChimeraLink.app into Applications\n"},
	} {
		if err := os.RemoveAll(cfg); err != nil {
			t.Fatal(err)
		}
		if tc.config {
			saveTestSettings(t, cfg, home, tc.firstRun, tc.atLogin)
		}
		c, out, errOut, f := newTestCLI(t, tc.goos)
		f.set(func(o *fakeOS) { o.loginItem, o.loginErr, o.installErr = tc.item, tc.loginErr, tc.installErr })
		code := c.run(append([]string{"install"}, tc.args...))
		s := f.snapshot()
		if code != tc.wantCode || !slices.Equal(s.installSteps, tc.steps) || s.loginItem != tc.wantItem {
			t.Errorf("%s: exit %d, steps %v, login item %v; want %d, %v, %v", tc.name, code, s.installSteps, s.loginItem, tc.wantCode, tc.steps, tc.wantItem)
		}
		if got := strings.Contains(out.String(), keptOff); got != tc.wantKeptLine {
			t.Errorf("%s: says it stays off = %v:\n%s", tc.name, got, out.String())
		}
		if errOut.String() != tc.wantErr {
			t.Errorf("%s: stderr %q, want %q", tc.name, errOut.String(), tc.wantErr)
		}
		if !tc.config {
			if _, err := os.Stat(filepath.Join(cfg, config.FileName)); !os.IsNotExist(err) {
				t.Errorf("%s: install created config.json (%v)", tc.name, err)
			}
			continue
		}
		st, err := config.OpenReadOnly(cfg, app.DefaultSettings())
		if err != nil {
			t.Fatal(err)
		}
		if s := st.Get(); s.LaunchAtLogin != tc.wantOn || s.FirstRunDone != tc.firstRun || s.DeviceName != "ubuntu" {
			t.Errorf("%s: settings afterwards: launch_at_login %v, first_run_done %v, device_name %q; want launch_at_login %v",
				tc.name, s.LaunchAtLogin, s.FirstRunDone, s.DeviceName, tc.wantOn)
		}
	}

	// A core that holds the core lock (it is still shutting down) keeps the settings
	// from being changed under it.
	old := coreStartWait
	coreStartWait = 300 * time.Millisecond
	t.Cleanup(func() { coreStartWait = old })
	saveTestSettings(t, cfg, home, true, true)
	lock, err := app.TryLockFile(filepath.Join(cfg, coreLockFile))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	if err := saveLoginOff(cfg); err == nil || !strings.Contains(err.Error(), "another ChimeraLink core is running") {
		t.Fatalf("saveLoginOff while a core holds the lock = %v", err)
	}
	if st, err := config.OpenReadOnly(cfg, app.DefaultSettings()); err != nil || !st.Get().LaunchAtLogin {
		t.Fatalf("the setting changed under a core: %v", err)
	}
}

// An update while the background service runs leaves the service's core running (no
// quit request): the install restarts the service itself, and systemd keeps holding the
// window port through chimeralink.socket. Without the service (or with --no-service) the
// running core is still asked to quit first.
func TestInstallKeepsTheRunningServiceForTheRestart(t *testing.T) {
	dir := t.TempDir()
	fi := startFakeInstance(t, dir) // answers ping but has no /api/local/quit
	c, _, errOut, f := newTestCLI(t, "linux")
	f.set(func(f *fakeOS) { f.service, f.active = true, true })
	if code := c.run([]string{"--config-dir", dir, "install"}); code != exitOK {
		t.Fatalf("install with the service running = %d %q (it must not ask the service's core to quit)", code, errOut.String())
	}
	if s := f.snapshot(); len(s.installOpts) != 1 || !s.installOpts[0].Service {
		t.Fatalf("install options = %+v", s.installOpts)
	}
	_ = fi

	// --no-service: the running core is asked to quit first (the fake can't, so the
	// install stops with the usual message).
	c, _, errOut, f = newTestCLI(t, "linux")
	f.set(func(f *fakeOS) { f.service, f.active = true, true })
	if code := c.run([]string{"--config-dir", dir, "install", "--no-service"}); code != exitFail || !strings.Contains(errOut.String(), "still running") {
		t.Fatalf("install --no-service = %d %q, want the quit attempt", code, errOut.String())
	}
}
