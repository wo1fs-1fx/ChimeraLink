//go:build unix

package platform

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRunCapturesOutputAndErrors(t *testing.T) {
	out, err := run("/bin/sh", []string{"-c", `printf 'out:%s' "$CHIMERALINK_X"; cat`}, runOpts{env: []string{"CHIMERALINK_X=é ✓"}, stdin: []byte("|in")})
	if err != nil || string(out) != "out:é ✓|in" {
		t.Fatalf("run = %q, %v", out, err)
	}
	_, err = run("/bin/sh", []string{"-c", "echo first >&2; echo 'real problem' >&2; exit 3"}, runOpts{})
	var ce *cmdError
	if !errors.As(err, &ce) || ce.exitCode != 3 || exitCodeOf(err) != 3 {
		t.Fatalf("exit error = %#v", err)
	}
	if !strings.Contains(err.Error(), "real problem") || !strings.Contains(stderrOf(err), "first") {
		t.Fatalf("error text = %q / %q", err, stderrOf(err))
	}
	if exitCodeOf(errors.New("x")) != -1 || stderrOf(nil) != "" {
		t.Fatal("helpers on foreign errors")
	}
}

func TestRunTimeout(t *testing.T) {
	start := time.Now()
	_, err := run("/bin/sleep", []string{"10"}, runOpts{timeout: 200 * time.Millisecond})
	var ce *cmdError
	if !errors.As(err, &ce) || !ce.timedOut {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("timeout not enforced")
	}
}

func TestRunOutputLimit(t *testing.T) {
	_, err := run("/bin/sh", []string{"-c", "head -c 5000 /dev/zero"}, runOpts{maxOut: 1000})
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunDiscardDoesNotWaitForDaemons(t *testing.T) {
	// Like xclip/wl-copy: the foreground process exits while a forked child lives on.
	start := time.Now()
	_, err := run("/bin/sh", []string{"-c", "(sleep 3 &) ; exit 0"}, runOpts{discard: true, stdin: []byte("x")})
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("run waited %v for a background child", time.Since(start))
	}
}

// trapScript waits until SIGINT, then writes "interrupted" to $0 and exits 0. The sleep
// is a background job (killed by the trap) so that the trap runs at once; its pid is
// written to $0.pid so that a test can reap it when the shell was killed instead.
const trapScript = `trap 'kill "$pid" 2>/dev/null; printf interrupted > "$0"; exit 0' INT
/bin/sleep 20 >/dev/null 2>&1 &
pid=$!
printf '%s' "$pid" > "$0.pid"
: > "$0.started"
wait "$pid"`

// killPidFileOnCleanup kills the process whose pid is stored in pidFile (if any) when
// the test ends, so that no helper outlives the test.
func killPidFileOnCleanup(t *testing.T, pidFile string) {
	t.Cleanup(func() {
		data, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 1 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
}

// waitForFile polls for p for up to five seconds and reports whether it appeared. It
// may be called from any goroutine.
func waitForFile(p string) bool {
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(p); err == nil {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// cancelWhenFileAppears cancels once p exists (or after five seconds).
func cancelWhenFileAppears(p string, cancel context.CancelFunc) {
	go func() {
		waitForFile(p)
		cancel()
	}()
}

func TestRunContextCancelInterrupts(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "marker")
	killPidFileOnCleanup(t, marker+".pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelWhenFileAppears(marker+".started", cancel)
	start := time.Now()
	_, err := run("/bin/sh", []string{"-c", trapScript, marker}, runOpts{ctx: ctx, interrupt: true, timeout: time.Minute})
	if err == nil || !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("run after cancel = %v (ctx %v)", err, ctx.Err())
	}
	var ce *cmdError
	if errors.As(err, &ce) && ce.timedOut {
		t.Fatal("cancellation reported as a timeout")
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("run returned %v after start", d)
	}
	if data, _ := os.ReadFile(marker); string(data) != "interrupted" {
		t.Fatalf("helper did not get SIGINT (marker %q)", data)
	}
}

func TestRunContextCancelKillsWithoutInterrupt(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "marker")
	killPidFileOnCleanup(t, marker+".pid") // the killed shell leaves its sleep behind
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelWhenFileAppears(marker+".started", cancel)
	if _, err := run("/bin/sh", []string{"-c", trapScript, marker}, runOpts{ctx: ctx, timeout: time.Minute}); err == nil {
		t.Fatal("killed helper reported success")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("SIGINT sent without interrupt")
	}
}

func TestRunInterruptIgnoredStillKilled(t *testing.T) {
	// A helper that ignores SIGINT is killed waitDelay after the cancellation.
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelWhenFileAppears(started, cancel)
	start := time.Now()
	_, err := run("/bin/sh", []string{"-c", `trap '' INT; : > "$0"; exec /bin/sleep 20`, started}, runOpts{ctx: ctx, interrupt: true, timeout: time.Minute})
	if err == nil {
		t.Fatal("helper reported success")
	}
	if d := time.Since(start); d > waitDelay+5*time.Second {
		t.Fatalf("helper ignoring SIGINT ran for %v", d)
	}
}

func TestRunParentDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := run("/bin/sleep", []string{"10"}, runOpts{ctx: ctx, timeout: time.Minute})
	var ce *cmdError
	if !errors.As(err, &ce) || !ce.timedOut {
		t.Fatalf("err = %v", err)
	}
}

func TestRunMissingProgram(t *testing.T) {
	if _, err := run(filepath.Join(t.TempDir(), "nope"), nil, runOpts{}); err == nil {
		t.Fatal("missing program succeeded")
	}
}

func TestStartBackground(t *testing.T) {
	err := startBackground(exec.Command("/bin/sh", "-c", "echo bad >&2; exit 4"), 3*time.Second, true)
	if exitCodeOf(err) != 4 || !strings.Contains(err.Error(), "bad") {
		t.Fatalf("early failure = %v", err)
	}
	if err := startBackground(exec.Command("/bin/sh", "-c", "exit 4"), 3*time.Second, false); err != nil {
		t.Fatalf("unchecked exit = %v", err)
	}
	start := time.Now()
	if err := startBackground(exec.Command("/bin/sleep", "1"), 100*time.Millisecond, true); err != nil {
		t.Fatalf("long-running = %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("waited for a long-running process")
	}
	if err := startBackground(exec.Command(filepath.Join(t.TempDir(), "nope")), 0, false); err == nil {
		t.Fatal("start of a missing program succeeded")
	}
}

// isolatedTemp gives the test a temporary directory of its own as $TMPDIR and checks,
// when the test ends, that nothing was left in it (stderr files are unlinked at once).
func isolatedTemp(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Cleanup(func() {
		if left, _ := os.ReadDir(dir); len(left) != 0 {
			t.Errorf("files left in the temporary directory: %v", left)
		}
	})
}

// survives is shell code for a program the helper leaves running that inherited its
// stdout and stderr (an application xdg-open or gio open starts, a new browser): it
// writes to stderr after the helper's WaitDelay has expired, then records in $0 that it
// is still alive (a write to a closed pipe would have killed it with SIGPIPE).
const survives = `( sleep 3; echo "app: Gtk-WARNING" >&2; echo "app: more" >&2; echo survived > "$0" ) & `

// TestStartBackgroundHelperLeavesProgram: a helper that exits at once but leaves
// a program holding its stderr is a success, reported at once, and the program
// survives its later writes to stderr.
func TestStartBackgroundHelperLeavesProgram(t *testing.T) {
	isolatedTemp(t)
	marker := filepath.Join(t.TempDir(), "app")
	start := time.Now()
	err := startBackground(exec.Command("/bin/sh", "-c", survives+"exit 0", marker), 3*time.Second, true)
	if err != nil {
		t.Fatalf("startBackground = %v, want success", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("startBackground took %v: it waited for the program the helper left running", d)
	}
	if !waitForFileFor(marker, 10*time.Second) {
		t.Fatal("the program the helper left running died writing to stderr")
	}

	// An early failure is still reported with the helper's stderr, at once, even when
	// the helper also left a program holding stderr.
	start = time.Now()
	err = startBackground(exec.Command("/bin/sh", "-c", `sleep 5 & echo "xdg-open: no method available" >&2; exit 4`), 3*time.Second, true)
	if exitCodeOf(err) != 4 || !strings.Contains(err.Error(), "no method available") {
		t.Fatalf("early failure = %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("early failure reported after %v", d)
	}
}

// Without a usable temporary directory the helper's stderr goes to the null device: an
// early failure is still reported (without its message).
func TestStartBackgroundWithoutTempDir(t *testing.T) {
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	err := startBackground(exec.Command("/bin/sh", "-c", "echo bad >&2; exit 4"), 3*time.Second, true)
	if exitCodeOf(err) != 4 || stderrOf(err) != "" {
		t.Fatalf("early failure = %v (stderr %q)", err, stderrOf(err))
	}
	if _, err := run("/bin/sh", []string{"-c", "echo bad >&2; exit 3"}, runOpts{discard: true}); exitCodeOf(err) != 3 {
		t.Fatalf("run with discard = %v", err)
	}
}

// TestStartBackgroundWaitDelayIsSuccess: when the caller gave the helper a pipe that a
// program left running keeps open, Wait ends with exec.ErrWaitDelay although the
// helper exited successfully: that is no failure.
func TestStartBackgroundWaitDelayIsSuccess(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "sleep 4 & exit 0")
	var out strings.Builder
	cmd.Stdout = &out // not an *os.File: a pipe the sleep inherits
	cmd.WaitDelay = 200 * time.Millisecond
	if err := startBackground(cmd, 3*time.Second, true); err != nil {
		t.Fatalf("startBackground = %v, want success", err)
	}
}

func TestRunWaitDelayIsSuccess(t *testing.T) {
	// The helper exits successfully; the sleep it leaves keeps stdout open past WaitDelay.
	start := time.Now()
	out, err := run("/bin/sh", []string{"-c", "sleep 4 & echo out"}, runOpts{})
	if err != nil || string(out) != "out\n" {
		t.Fatalf("run = %q, %v", out, err)
	}
	if d := time.Since(start); d > waitDelay+time.Second {
		t.Fatalf("run took %v", d)
	}
}

// TestRunDiscardKeepsStderr: helpers run with discard (clipboard owners) still explain
// their failures (systemd-run's or the helper's own message), without a pipe.
func TestRunDiscardKeepsStderr(t *testing.T) {
	isolatedTemp(t)
	_, err := run("/bin/sh", []string{"-c", "echo 'Failed to start transient scope unit: Access denied' >&2; exit 1"}, runOpts{discard: true, stdin: []byte("x")})
	if exitCodeOf(err) != 1 || !strings.Contains(err.Error(), "Access denied") || !strings.Contains(stderrOf(err), "transient scope") {
		t.Fatalf("failing helper with discard: %v", err)
	}
	// A daemon left behind survives its writes to stderr.
	marker := filepath.Join(t.TempDir(), "daemon")
	start := time.Now()
	if _, err := run("/bin/sh", []string{"-c", survives + "exit 0", marker}, runOpts{discard: true, stdin: []byte("text")}); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("run waited %v for the daemon", d)
	}
	if !waitForFileFor(marker, 10*time.Second) {
		t.Fatal("the daemon died writing to stderr")
	}
}

// waitForFileFor polls for p for up to d and reports whether it appeared.
func waitForFileFor(p string, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if _, err := os.Stat(p); err == nil {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestStartDetached(t *testing.T) {
	if _, err := exec.LookPath("ps"); err != nil {
		t.Skip("ps is not installed")
	}
	// macOS's ps is setuid root, which a sandbox (sandbox-exec) may refuse to run.
	if out, err := exec.Command("ps", "-o", "pgid=", "-p", strconv.Itoa(os.Getpid())).Output(); err != nil || strings.TrimSpace(string(out)) == "" {
		t.Skipf("ps doesn't run here: %v", err)
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	// A new session also means a new process group: compare the process groups of the
	// detached shell and of its parent (this test process).
	if err := StartDetached("/bin/sh", []string{"-c", `ps -o pgid= -p $$ > "$0.tmp"; ps -o pgid= -p $PPID >> "$0.tmp"; mv "$0.tmp" "$0"`, marker}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, err := os.ReadFile(marker)
		if err == nil && strings.Count(string(data), "\n") >= 2 {
			lines := strings.Fields(string(data))
			if len(lines) == 2 && lines[0] == lines[1] {
				t.Fatalf("detached child shares the parent's process group: %q", lines)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("detached process did not run (%v)", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestFileManagerScriptMakesPathsAbsolute(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "args.txt")
	// A fake "chimeralink" that records its arguments one per line.
	fake := filepath.Join(dir, "it's fake")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nfor a do printf '%s\\n' \"$a\"; done > '"+out+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "Send with ChimeraLink")
	if err := os.WriteFile(script, fileManagerScript(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(script, "a b.txt", "-rf", "/abs/path", "sub/dir")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PWD="+dir)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("script: %v: %s", err, b)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	want := []string{"send", dir + "/a b.txt", dir + "/-rf", "/abs/path", dir + "/sub/dir"}
	if !slices.Equal(got, want) {
		t.Fatalf("args = %q, want %q", got, want)
	}
}
