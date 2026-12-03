package app

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrLocked is returned by TryLockFile when another process holds the lock.
var ErrLocked = errors.New("locked by another process")

// FileLock is an exclusive advisory lock on a file, held until Release or the end of
// the process: flock(2) on unix, LockFileEx on Windows (on a byte far beyond the
// file's content, so other processes can still read it). The file holds the owner's
// PID as text. Lock files are never deleted: removing one races with processes that
// already opened it.
type FileLock struct {
	path string
	f    *os.File
	once sync.Once
}

// TryLockFile takes the lock on path without waiting, creating the file (0600) if
// needed, and writes this process's PID into it. It returns ErrLocked when another
// process (or another FileLock in this process) holds it.
func TryLockFile(path string) (*FileLock, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Truncate(0); err == nil {
		_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	}
	return &FileLock{path: path, f: f}, nil
}

// Release unlocks and closes the lock file (idempotent; safe on a nil lock).
func (l *FileLock) Release() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		unlockFile(l.f)
		_ = l.f.Close()
	})
}

// Path returns the lock file's location.
func (l *FileLock) Path() string { return l.path }

// LockFileHolder reports whether another process currently holds the lock on path,
// and the PID recorded in the file (0 when unknown). A missing file is not held.
func LockFileHolder(path string) (pid int, held bool) {
	pid = readPIDFile(path)
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return pid, false
	}
	defer f.Close()
	if err := lockFile(f); err != nil {
		return pid, errors.Is(err, ErrLocked)
	}
	unlockFile(f)
	return pid, false
}

// readPIDFile returns the positive integer at the start of the file, or 0.
func readPIDFile(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 64))
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

// ---- the core single-instance lock (SPEC §8.3) ----

// coreLockFileName is held by every full core (not by ephemeral CLI cores).
const coreLockFileName = "core.lock"

// coreLockWait is how long a starting core waits for the core lock (it covers a
// service restart or a core that is still shutting down); tests shorten it.
var coreLockWait = 10 * time.Second

// coreLockPoll is the retry interval while waiting for the core lock.
const coreLockPoll = 100 * time.Millisecond

// CoreRunningError says that another core holds the config directory's core lock.
type CoreRunningError struct {
	PID int // 0 when unknown
}

func (e *CoreRunningError) Error() string {
	if e.PID > 0 {
		return fmt.Sprintf("another ChimeraLink core is running (pid %d)", e.PID)
	}
	return "another ChimeraLink core is running"
}

// coreLockPath returns <dir>/core.lock.
func coreLockPath(dir string) string { return filepath.Join(dir, coreLockFileName) }

// CoreLockHeld reports whether a full ChimeraLink core (running, starting or shutting
// down) holds dir's core lock, and its PID: from runtime.json when present, else
// from the lock file. It never blocks.
func CoreLockHeld(dir string) (pid int, held bool) {
	lockPID, held := LockFileHolder(coreLockPath(dir))
	return corePID(dir, lockPID), held
}

// corePID prefers the PID in runtime.json over the one in the lock file.
func corePID(dir string, lockPID int) int {
	if info, err := ReadRuntime(dir); err == nil && info.PID > 0 {
		return info.PID
	}
	return lockPID
}

// acquireCoreLock takes dir's core lock, retrying for up to coreLockWait while
// another core holds it; then it fails with a *CoreRunningError.
func acquireCoreLock(dir string) (*FileLock, error) {
	path := coreLockPath(dir)
	deadline := time.Now().Add(coreLockWait)
	for {
		l, err := TryLockFile(path)
		if err == nil {
			return l, nil
		}
		if !errors.Is(err, ErrLocked) {
			return nil, fmt.Errorf("locking %s: %w", path, err)
		}
		if !time.Now().Before(deadline) {
			return nil, &CoreRunningError{PID: corePID(dir, readPIDFile(path))}
		}
		time.Sleep(coreLockPoll)
	}
}
