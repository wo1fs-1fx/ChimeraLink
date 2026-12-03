package app

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"chimeralink/internal/identity"
)

// setCoreLockWait shortens the core lock retry for one test.
func setCoreLockWait(t *testing.T, d time.Duration) {
	t.Helper()
	old := coreLockWait
	coreLockWait = d
	t.Cleanup(func() { coreLockWait = old })
}

// dirState records every file below dir (path → size and mtime).
func dirState(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && p == dir {
			return filepath.SkipDir
		}
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		out[rel] = fmt.Sprintf("%v %d %d", fi.IsDir(), fi.Size(), fi.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func sameState(t *testing.T, what string, before, after map[string]string) {
	t.Helper()
	for k, v := range after {
		if before[k] != v {
			t.Errorf("%s: %s was written (%q -> %q)", what, k, before[k], v)
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			t.Errorf("%s: %s was removed", what, k)
		}
	}
}

// fullCoreOptions are options for a real core on loopback only.
func fullCoreOptions(t *testing.T, dir string) Options {
	return Options{
		ConfigDir: dir, Mode: ModeHeadless, Port: freePort(t), UIPort: AnyPort,
		Loopback: true, NoMulticast: true, NoBroadcast: true, NoAutoScan: true,
		Stdout: io.Discard, Stderr: io.Discard, sys: newFakeSys().funcs(),
	}
}

func ephemeralOptions(t *testing.T, dir string) Options {
	o := fullCoreOptions(t, dir)
	o.Ephemeral, o.UIPort = true, 0
	return o
}

func TestSecondCoreFailsWithThePID(t *testing.T) {
	setCoreLockWait(t, 300*time.Millisecond)
	e := newTestEnv(t, ModeHeadless)
	if pid, held := CoreLockHeld(e.dir); !held || pid != os.Getpid() {
		t.Fatalf("CoreLockHeld = %d %v", pid, held)
	}
	before := dirState(t, e.dir)
	start := time.Now()
	_, err := New(fullCoreOptions(t, e.dir))
	cre, ok := errors.AsType[*CoreRunningError](err)
	if !ok || cre.PID != os.Getpid() || err.Error() != fmt.Sprintf("another ChimeraLink core is running (pid %d)", os.Getpid()) {
		t.Fatalf("second core: %v", err)
	}
	if waited := time.Since(start); waited < 250*time.Millisecond {
		t.Fatalf("the second core gave up after %v instead of retrying", waited)
	}
	sameState(t, "blocked core", before, dirState(t, e.dir))

	// Without runtime.json the PID comes from the lock file.
	if err := os.Remove(filepath.Join(e.dir, runtimeFileName)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.dir, coreLockFileName), []byte("4242\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(fullCoreOptions(t, e.dir)); err == nil || err.Error() != "another ChimeraLink core is running (pid 4242)" {
		t.Fatalf("without runtime.json: %v", err)
	}
	_ = e.a.Close()
	if _, held := CoreLockHeld(e.dir); held {
		t.Fatal("the core lock is still held after Close")
	}
}

func TestSecondCoreStartsWhenTheFirstExits(t *testing.T) {
	setCoreLockWait(t, 8*time.Second)
	e := newTestEnv(t, ModeHeadless)
	if _, err := identity.LoadOrCreate(e.dir); err != nil {
		t.Fatal(err)
	}
	type result struct {
		a   *App
		err error
	}
	done := make(chan result, 1)
	go func() {
		b, err := New(fullCoreOptions(t, e.dir))
		done <- result{b, err}
	}()
	select {
	case r := <-done:
		if r.a != nil {
			_ = r.a.Close()
		}
		t.Fatalf("a second core started while the first runs: %v", r.err)
	case <-time.After(500 * time.Millisecond):
	}
	_ = e.a.Close()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("second core: %v", r.err)
		}
		defer r.a.Close()
		info, err := ReadRuntime(e.dir)
		if err != nil || info.UIPort != r.a.UIPort() || info.Token != e.a.token {
			t.Fatalf("runtime.json of the second core: %+v %v (token reused: %v)", info, err, info.Token == e.a.token)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the second core did not start after the first exited")
	}
}

func TestEphemeralCoreRunsBesideFullCoreAndWritesNothing(t *testing.T) {
	setCoreLockWait(t, 10*time.Second)
	e := newTestEnv(t, ModeHeadless)
	if _, err := identity.LoadOrCreate(e.dir); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // let the full core finish its start-up writes
	before := dirState(t, e.dir)

	start := time.Now()
	eph, err := New(ephemeralOptions(t, e.dir))
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("the ephemeral core waited %v (for the core lock?)", took)
	}
	if eph.UIPort() != 0 || eph.Token() != "" || eph.store.ReadOnly() != true {
		t.Fatalf("ephemeral core: ui port %d, token %q, read-only store %v", eph.UIPort(), eph.Token(), eph.store.ReadOnly())
	}
	// What "send --to 127.0.0.1:9" does: the address is not remembered.
	if _, err := eph.AddDevice(t.Context(), "127.0.0.1:9"); err == nil {
		t.Fatal("expected no device at 127.0.0.1:9")
	}
	_ = eph.Refresh()
	_ = eph.State()
	_ = eph.Close()
	sameState(t, "ephemeral core", before, dirState(t, e.dir))
	if _, held := CoreLockHeld(e.dir); !held {
		t.Fatal("the full core lost its lock")
	}
}

func TestEphemeralCoreFirstUseCreatesOnlyTheIdentity(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "chimeralink")
	a, err := New(ephemeralOptions(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	id := a.SelfID()
	_ = a.Close()
	var names []string
	for k := range dirState(t, dir) {
		names = append(names, k)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{".", coreLockFileName, identityFileName}) {
		t.Fatalf("files after the first ephemeral run: %v", names)
	}
	before := dirState(t, dir)
	b, err := New(ephemeralOptions(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	if b.SelfID() != id {
		t.Fatal("the identity was not reused")
	}
	_ = b.Close()
	sameState(t, "second ephemeral run", before, dirState(t, dir))
}

func TestEphemeralCoreLeavesIdentityToStartingCore(t *testing.T) {
	e := newTestEnv(t, ModeHeadless) // holds the lock; no identity.pem yet
	before := dirState(t, e.dir)
	a, err := New(ephemeralOptions(t, e.dir))
	if err != nil {
		t.Fatal(err)
	}
	if a.SelfID() == "" {
		t.Fatal("no temporary identity")
	}
	_ = a.Close()
	sameState(t, "ephemeral core next to a starting core", before, dirState(t, e.dir))
}

func TestEphemeralCoreLeavesDamagedIdentityAlone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, identityFileName)
	if err := os.WriteFile(path, []byte("-----BEGIN CERTIFICATE-----\nbroken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := dirState(t, dir)
	a, err := New(ephemeralOptions(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	_ = a.Close()
	sameState(t, "damaged identity", before, dirState(t, dir))
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), "broken") {
		t.Fatal("the damaged identity was replaced")
	}
}

func TestFileLockHelpers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	if pid, held := LockFileHolder(path); held || pid != 0 {
		t.Fatalf("missing file: %d %v", pid, held)
	}
	l, err := TryLockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := TryLockFile(path); !errors.Is(err, ErrLocked) {
		t.Fatalf("second lock: %v", err)
	}
	if pid, held := LockFileHolder(path); !held || pid != os.Getpid() {
		t.Fatalf("holder = %d %v", pid, held)
	}
	l.Release()
	l.Release() // idempotent
	if _, held := LockFileHolder(path); held {
		t.Fatal("still held after Release")
	}
	l2, err := TryLockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	l2.Release()
	var nilLock *FileLock
	nilLock.Release()
}
