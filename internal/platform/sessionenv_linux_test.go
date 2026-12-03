//go:build linux

package platform

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// listenUnix creates a Unix socket at path and closes it when the test ends.
func listenUnix(t *testing.T, path string) {
	t.Helper()
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen %s: %v", path, err)
	}
	t.Cleanup(func() { l.Close() })
}

// noOwnDisplay makes this process look like the boot-time service: no display at all.
// INVOCATION_ID is cleared so that GUI helpers start directly (scope_linux_test.go sets
// it where wanted).
func noOwnDisplay(t *testing.T) {
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("DISPLAY", "")
	t.Setenv("INVOCATION_ID", "")
	resetSessionEnv()
	t.Cleanup(resetSessionEnv)
}

// fakeManager makes `systemctl --user show-environment` print out.
func fakeManager(t *testing.T, out string) *int {
	t.Helper()
	calls := 0
	old := managerEnvironment
	managerEnvironment = func() ([]byte, error) { calls++; return []byte(out), nil }
	t.Cleanup(func() { managerEnvironment = old })
	return &calls
}

func TestParseEnvironment(t *testing.T) {
	got := parseEnvironment([]byte("HOME=/home/a\nWAYLAND_DISPLAY=wayland-0\nODD=$'a\\nb'\nNOEQUALS\n=x\nXDG_RUNTIME_DIR=/run/user/1000\r\n"))
	want := map[string]string{"HOME": "/home/a", "WAYLAND_DISPLAY": "wayland-0", "XDG_RUNTIME_DIR": "/run/user/1000"}
	if len(got) != len(want) {
		t.Fatalf("parseEnvironment = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

func TestLiveSessionEnv(t *testing.T) {
	runtime := t.TempDir()
	listenUnix(t, filepath.Join(runtime, "wayland-0"))
	if err := os.WriteFile(filepath.Join(runtime, "not-a-socket"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{
		"WAYLAND_DISPLAY": "wayland-0", "XDG_RUNTIME_DIR": runtime, "XDG_CURRENT_DESKTOP": "ubuntu:GNOME",
		"XDG_SESSION_TYPE": "wayland", "DBUS_SESSION_BUS_ADDRESS": "unix:path=" + runtime + "/bus", "HOME": "/home/a",
	}
	// The service already has XDG_RUNTIME_DIR and the bus address: those are not repeated.
	own := map[string]string{"XDG_RUNTIME_DIR": runtime, "DBUS_SESSION_BUS_ADDRESS": "unix:path=" + runtime + "/bus"}
	got := liveSessionEnv(vars, func(k string) string { return own[k] })
	want := []string{"WAYLAND_DISPLAY=wayland-0", "XDG_SESSION_TYPE=wayland", "XDG_CURRENT_DESKTOP=ubuntu:GNOME"}
	if !slices.Equal(got, want) {
		t.Fatalf("live session env = %q, want %q", got, want)
	}

	none := func(string) string { return "" }
	for name, v := range map[string]map[string]string{
		"stale socket name":   {"WAYLAND_DISPLAY": "wayland-9", "XDG_RUNTIME_DIR": runtime},
		"not a socket":        {"WAYLAND_DISPLAY": "not-a-socket", "XDG_RUNTIME_DIR": runtime},
		"no runtime dir":      {"WAYLAND_DISPLAY": "wayland-0"},
		"path traversal":      {"WAYLAND_DISPLAY": "../" + filepath.Base(runtime) + "/wayland-0", "XDG_RUNTIME_DIR": runtime},
		"remote X display":    {"DISPLAY": "otherhost:0"},
		"missing X socket":    {"DISPLAY": ":97"},
		"nobody logged in":    {"HOME": "/home/a"},
		"garbage X display":   {"DISPLAY": ":a"},
		"empty X display num": {"DISPLAY": ":"},
	} {
		if got := liveSessionEnv(v, none); got != nil {
			t.Errorf("%s: got %q, want nil", name, got)
		}
	}

	// An absolute WAYLAND_DISPLAY path works without XDG_RUNTIME_DIR.
	abs := map[string]string{"WAYLAND_DISPLAY": filepath.Join(runtime, "wayland-0")}
	if got := liveSessionEnv(abs, none); len(got) != 1 || !strings.HasPrefix(got[0], "WAYLAND_DISPLAY=/") {
		t.Errorf("absolute socket path: got %q", got)
	}
}

func TestX11Live(t *testing.T) {
	dir := t.TempDir()
	old := x11SocketDir
	x11SocketDir = dir
	t.Cleanup(func() { x11SocketDir = old })
	listenUnix(t, filepath.Join(dir, "X1"))
	for display, want := range map[string]bool{":1": true, ":1.0": true, ":0": false, "host:1": false, "": false, ":1x": false} {
		if got := x11Live(display); got != want {
			t.Errorf("x11Live(%q) = %v, want %v", display, got, want)
		}
	}
}

func TestSessionEnvBorrowedAndCached(t *testing.T) {
	noOwnDisplay(t)
	runtime := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	listenUnix(t, filepath.Join(runtime, "wayland-0"))
	calls := fakeManager(t, "WAYLAND_DISPLAY=wayland-0\nXDG_RUNTIME_DIR="+runtime+"\nXDG_SESSION_TYPE=wayland\n")

	if !desktopReachable() {
		t.Fatal("desktopReachable() = false with a live borrowed session")
	}
	if hasDesktopSession() {
		t.Fatal("hasDesktopSession() must only report this process's own display")
	}
	if got := sessionValue("WAYLAND_DISPLAY"); got != "wayland-0" {
		t.Fatalf("sessionValue(WAYLAND_DISPLAY) = %q", got)
	}
	env := guiEnv()
	if !slices.Contains(env, "WAYLAND_DISPLAY=wayland-0") || !slices.Contains(env, "XDG_SESSION_TYPE=wayland") {
		t.Fatalf("guiEnv lacks the session variables: %q", env)
	}
	if *calls != 1 {
		t.Fatalf("user manager asked %d times, want 1 (cached)", *calls)
	}

	// After the cache expires a logged-out session (socket gone) is noticed.
	sessionEnvCache.mu.Lock()
	sessionEnvCache.at = time.Now().Add(-sessionEnvTTL - time.Second)
	sessionEnvCache.mu.Unlock()
	os.Remove(filepath.Join(runtime, "wayland-0"))
	if desktopReachable() || guiEnv() != nil {
		t.Fatal("a logged-out session must not be borrowed")
	}
}

func TestSessionEnvNotUsedWithOwnDisplay(t *testing.T) {
	resetSessionEnv()
	t.Cleanup(resetSessionEnv)
	t.Setenv("WAYLAND_DISPLAY", "wayland-1")
	calls := fakeManager(t, "WAYLAND_DISPLAY=wayland-0\n")
	if sessionEnv() != nil || guiEnv() != nil || *calls != 0 {
		t.Fatalf("a process with its own display must inherit it (calls=%d)", *calls)
	}
	if got := sessionValue("WAYLAND_DISPLAY"); got != "wayland-1" {
		t.Fatalf("sessionValue = %q, want our own wayland-1", got)
	}
}

// TestXdgOpenGetsBorrowedSession runs the real xdgOpen with a fake xdg-open that records
// its environment, as the boot-time service would when the user clicks "Open".
func TestXdgOpenGetsBorrowedSession(t *testing.T) {
	noOwnDisplay(t)
	runtime := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	listenUnix(t, filepath.Join(runtime, "wayland-0"))
	fakeManager(t, "WAYLAND_DISPLAY=wayland-0\nXDG_CURRENT_DESKTOP=ubuntu:GNOME\n")

	bin := t.TempDir()
	record := filepath.Join(t.TempDir(), "env.txt")
	script := "#!/bin/sh\nenv > '" + record + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "xdg-open"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	if err := xdgOpen("/tmp"); err != nil {
		t.Fatalf("xdgOpen: %v", err)
	}
	var got []byte
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if b, err := os.ReadFile(record); err == nil && len(b) > 0 {
			got = b
			break
		}
	}
	env := string(got)
	if !strings.Contains(env, "WAYLAND_DISPLAY=wayland-0\n") || !strings.Contains(env, "XDG_CURRENT_DESKTOP=ubuntu:GNOME\n") {
		t.Fatalf("xdg-open did not get the borrowed session env:\n%s", env)
	}
}
