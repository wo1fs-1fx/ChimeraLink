package platform

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// Timeouts for helper processes.
const (
	quickTimeout   = 5 * time.Second  // read-only queries (scutil, sysctl, hostnamectl…)
	actionTimeout  = 15 * time.Second // open/reveal/notify/clipboard
	installTimeout = 30 * time.Second // shortcut creation, pbs -update, xdg-mime…
	dialogTimeout  = time.Hour        // native pickers: the user may take a while
	adminTimeout   = 10 * time.Minute // UAC prompt + firewall changes
	waitDelay      = 2 * time.Second  // how long Wait waits for pipes after exit
)

// Output limits.
const (
	maxOutputBytes    = 1 << 20  // default stdout cap of helper processes
	maxStderrBytes    = 64 << 10 // stderr cap (only used for error messages)
	maxClipboardBytes = 16 << 20 // largest clipboard text read or written
	maxPickerBytes    = 16 << 20 // largest picker output (many long paths)
)

// runOpts configures run.
type runOpts struct {
	// ctx is the parent context (default context.Background()): when it ends, the
	// helper is stopped like on a timeout.
	ctx context.Context
	// interrupt stops the helper with SIGINT instead of SIGKILL on cancellation or
	// timeout (unix), so it can clean up; it is killed if still running waitDelay
	// later. Elsewhere the helper is killed at once.
	interrupt bool
	timeout   time.Duration // default actionTimeout
	env       []string      // extra KEY=VALUE entries appended to the environment
	dir       string        // working directory ("": this process's)
	stdin     []byte        // data written to stdin (nil: stdin is the null device)
	maxOut    int           // stdout cap in bytes (default maxOutputBytes)
	console   bool          // Windows console helper: start hidden (no window flash)
	dialog    bool          // with console: the helper shows its own dialog windows

	// discard: do not capture stdout, and give stderr an unlinked temporary file
	// instead of a pipe (read back only if the helper fails), for helpers that fork a
	// daemon (clipboard owners): the daemon inherits both and would otherwise keep Wait
	// waiting, then die of SIGPIPE writing to a closed pipe.
	discard bool
}

// cmdError describes a failed helper process.
type cmdError struct {
	name     string // base name of the program
	exitCode int    // -1 when the process did not exit normally
	stderr   string // trimmed stderr (possibly truncated)
	timedOut bool
	err      error
}

func (e *cmdError) Error() string {
	switch {
	case e.timedOut:
		return fmt.Sprintf("%s did not finish in time", e.name)
	case e.stderr != "":
		return fmt.Sprintf("%s failed: %s", e.name, lastLine(e.stderr, 300))
	default:
		return fmt.Sprintf("%s failed: %v", e.name, e.err)
	}
}

func (e *cmdError) Unwrap() error { return e.err }

// exitCodeOf returns the exit code carried by err (a *cmdError), or -1.
func exitCodeOf(err error) int {
	var ce *cmdError
	if errors.As(err, &ce) {
		return ce.exitCode
	}
	return -1
}

// stderrOf returns the captured stderr carried by err (a *cmdError), or "".
func stderrOf(err error) string {
	var ce *cmdError
	if errors.As(err, &ce) {
		return ce.stderr
	}
	return ""
}

// newCommand returns an exec.Cmd for name with the package defaults applied.
func newCommand(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.WaitDelay = waitDelay
	return cmd
}

// detachedDir returns the working directory for children that may outlive the request
// or this process (detached programs, browser windows, the programs that open files
// and URLs, clipboard owners): the user's home directory, else the file system root.
// They must never keep the folder ChimeraLink was started from busy, such as a USB stick
// that then can't be ejected or a network share. "" means "this process's".
func detachedDir() string {
	if h, err := homeDir(); err == nil && dirExists(h) {
		return h
	}
	return rootDir()
}

// setDir makes dir the working directory of cmd and keeps $PWD consistent with it:
// exec sets PWD itself only when cmd.Env is nil, so call setDir after setting cmd.Env.
// An empty dir changes nothing.
func setDir(cmd *exec.Cmd, dir string) {
	if dir == "" {
		return
	}
	cmd.Dir = dir
	if cmd.Env != nil && runtime.GOOS != "windows" && runtime.GOOS != "plan9" {
		cmd.Env = append(cmd.Env, "PWD="+dir) // the last entry wins
	}
}

// scopeRunner is the program that starts a helper in a scope of its own (Linux, see
// scope_linux.go); errors are named after the helper it runs instead.
const scopeRunner = "systemd-run"

// programName returns the base name of the program that path and args run, for error
// messages: for systemd-run, the program after "--".
func programName(path string, args []string) string {
	base := filepath.Base(path)
	if base == scopeRunner {
		if i := slices.Index(args, "--"); i >= 0 && i+1 < len(args) {
			return filepath.Base(args[i+1])
		}
	}
	return base
}

// run executes name with args (never through a shell), waits for it with a timeout and
// returns its stdout. A non-zero exit, a timeout or an oversized output is an error
// (a *cmdError for process failures).
func run(name string, args []string, o runOpts) ([]byte, error) {
	parent := o.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, cmp.Or(o.timeout, actionTimeout))
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = waitDelay
	if o.interrupt {
		interruptOnCancel(cmd)
	}
	if len(o.env) > 0 {
		cmd.Env = append(os.Environ(), o.env...)
	}
	setDir(cmd, o.dir)
	if o.stdin != nil {
		cmd.Stdin = bytes.NewReader(o.stdin)
	}
	stdout := &cappedBuffer{max: cmp.Or(o.maxOut, maxOutputBytes)}
	stderr := &cappedBuffer{max: maxStderrBytes}
	var errFile *os.File
	if o.discard {
		if errFile = newStderrFile(); errFile != nil {
			cmd.Stderr = errFile
			defer errFile.Close()
		}
	} else {
		cmd.Stdout, cmd.Stderr = stdout, stderr
	}
	switch {
	case o.console && o.dialog:
		noConsoleWindow(cmd)
	case o.console:
		hideConsole(cmd)
	}
	if err := cmd.Run(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		// (ErrWaitDelay: the helper exited successfully, but a process it left running
		// still holds its output pipes.)
		msg := stderr.String()
		if errFile != nil {
			msg = readStderrFile(errFile)
		}
		ce := &cmdError{name: programName(name, args), exitCode: -1, stderr: strings.TrimSpace(msg), err: err}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			ce.exitCode = ee.ExitCode()
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			ce.timedOut = true
		}
		return stdout.Bytes(), ce
	}
	if stdout.overflow {
		return nil, fmt.Errorf("%s: output exceeds %d bytes", programName(name, args), stdout.max)
	}
	return stdout.Bytes(), nil
}

// startBackground starts cmd and reaps it in a background goroutine (which ends when
// the process exits). When grace > 0 it waits up to grace for an early exit and, if
// checkExit is set, reports a non-zero exit status as an error (with the helper's
// stderr); a process still running after grace counts as success.
//
// The helpers started this way (StartDetached, xdg-open and gio open, browsers) may
// leave programs running that inherit their standard output and error: the
// application xdg-open launches, a new browser. Those never get a pipe: stdout and
// stderr default to the null device, and the stderr captured for checkExit is an
// unlinked temporary file. With a pipe, Wait would wait for the program (and fail with
// exec.ErrWaitDelay after cmd.WaitDelay), and once our end closed (WaitDelay, or this
// process exiting) the program would die of SIGPIPE on its next write to stderr.
// exec.ErrWaitDelay (the helper exited successfully, but a program left running holds
// a pipe the caller set) counts as success.
func startBackground(cmd *exec.Cmd, grace time.Duration, checkExit bool) error {
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = waitDelay
	}
	var errFile *os.File
	var errBuf *cappedBuffer
	if checkExit && grace > 0 && cmd.Stderr == nil {
		if errFile = newStderrFile(); errFile != nil {
			cmd.Stderr = errFile
		} else if runtime.GOOS == "windows" {
			// No unlinked files there; Windows helpers leave no programs holding it.
			errBuf = &cappedBuffer{max: maxStderrBytes}
			cmd.Stderr = errBuf
		}
	}
	// Our copy of the file is not needed once the helper has started; the helper's own
	// copy (and that of any program it leaves running) stays open.
	closeErrFile := func() {
		if errFile != nil {
			_ = errFile.Close()
		}
	}
	var args []string
	if len(cmd.Args) > 1 {
		args = cmd.Args[1:]
	}
	if err := cmd.Start(); err != nil {
		closeErrFile()
		return fmt.Errorf("start %s: %w", programName(cmd.Path, args), err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	if grace <= 0 {
		closeErrFile()
		return nil
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	defer closeErrFile()
	select {
	case err := <-done:
		if err != nil && checkExit && !errors.Is(err, exec.ErrWaitDelay) {
			ce := &cmdError{name: programName(cmd.Path, args), exitCode: -1, err: err}
			switch {
			case errFile != nil:
				ce.stderr = readStderrFile(errFile)
			case errBuf != nil:
				ce.stderr = strings.TrimSpace(errBuf.String())
			}
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				ce.exitCode = ee.ExitCode()
			}
			return ce
		}
		return nil
	case <-timer.C:
		return nil
	}
}

// newStderrFile returns an unlinked temporary file to give a helper as its standard
// error instead of a pipe (see startBackground), or nil when none can be made (the
// helper's stderr then goes to the null device) and on Windows, where an open file
// can't be unlinked.
func newStderrFile() *os.File {
	if runtime.GOOS == "windows" {
		return nil
	}
	f, err := os.CreateTemp("", "chimeralink-stderr-*")
	if err != nil {
		return nil
	}
	if err := os.Remove(f.Name()); err != nil {
		_ = f.Close()
		return nil
	}
	return f
}

// readStderrFile returns what a helper wrote to its stderr file f (at most
// maxStderrBytes), trimmed.
func readStderrFile(f *os.File) string {
	b := make([]byte, maxStderrBytes)
	n, _ := f.ReadAt(b, 0)
	return strings.TrimSpace(string(b[:n]))
}

// lookPath returns the absolute path of the first program in names found in $PATH.
func lookPath(names ...string) (string, bool) {
	for _, n := range names {
		if p, err := exec.LookPath(n); err == nil {
			return p, true
		}
	}
	return "", false
}

// cappedBuffer is an io.Writer that keeps at most max bytes and records overflow
// instead of failing (so a chatty child never blocks on a full pipe).
type cappedBuffer struct {
	buf      bytes.Buffer
	max      int
	overflow bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if room := c.max - c.buf.Len(); len(p) > room {
		c.overflow = true
		if room > 0 {
			c.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return c.buf.Write(p)
}

func (c *cappedBuffer) Bytes() []byte  { return c.buf.Bytes() }
func (c *cappedBuffer) String() string { return c.buf.String() }

// lastLine returns the last non-empty line of s, truncated to max bytes.
func lastLine(s string, max int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			s = l
			break
		}
	}
	if len(s) > max {
		s = strings.ToValidUTF8(s[:max], "") + "…"
	}
	return s
}
