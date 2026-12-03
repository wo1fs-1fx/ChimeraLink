//go:build unix

package platform

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Long-lived children never keep the folder ChimeraLink was started from (a USB stick, a
// network share) busy: they run in the home directory, else in /.

// physical resolves symlinks in p (macOS: /var is /private/var).
func physical(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// startDetachedPwd runs StartDetached with a shell that records its physical working
// directory and $PWD (as the shell sees it: shells repair a stale $PWD), and returns
// both.
func startDetachedPwd(t *testing.T) (pwd, envPWD string) {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "pwd")
	if err := StartDetached("/bin/sh", []string{"-c", `{ pwd -P; printf '%s\n' "$PWD"; } > "$0.tmp" && mv "$0.tmp" "$0"`, marker}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if data, err := os.ReadFile(marker); err == nil {
			lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
			if len(lines) != 2 {
				t.Fatalf("marker = %q", data)
			}
			return lines[0], lines[1]
		}
		if time.Now().After(deadline) {
			t.Fatal("the detached process did not run")
		}
	}
}

func TestStartDetachedWorkingDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	stick := t.TempDir()
	t.Chdir(stick) // e.g. install-linux.sh run from a USB stick
	if pwd, envPWD := startDetachedPwd(t); pwd != physical(t, home) || physical(t, envPWD) != pwd {
		t.Fatalf("detached process runs in %q (PWD %q), want the home directory %q", pwd, envPWD, home)
	}

	// No usable home directory: the root directory.
	for _, h := range []string{filepath.Join(home, "missing"), "", "relative/home"} {
		t.Setenv("HOME", h)
		if pwd, envPWD := startDetachedPwd(t); pwd != "/" || envPWD != "/" {
			t.Fatalf("HOME=%q: detached process runs in %q (PWD %q), want /", h, pwd, envPWD)
		}
	}

	// A relative executable path still names a file below our working directory.
	if err := os.Mkdir(filepath.Join(stick, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	if err := os.WriteFile(filepath.Join(stick, "bin", "tool"), []byte("#!/bin/sh\n: > '"+marker+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := StartDetached(filepath.Join("bin", "tool"), nil); err != nil {
		t.Fatal(err)
	}
	if !waitForFile(marker) {
		t.Fatal("relative executable did not run")
	}
}

func TestRunWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(t.TempDir())
	for _, env := range [][]string{nil, {"CHIMERALINK_X=1"}} {
		out, err := run("/bin/sh", []string{"-c", "pwd -P"}, runOpts{dir: dir, env: env})
		if err != nil || string(out) != physical(t, dir)+"\n" {
			t.Errorf("env %q: run in %q, %v; want %q", env, out, err, dir)
		}
		// $PWD as passed (env prints its environment as it got it).
		out, err = run("/usr/bin/env", nil, runOpts{dir: dir, env: env})
		if err != nil {
			t.Fatal(err)
		}
		var pwd []string
		for _, line := range strings.Split(string(out), "\n") {
			if v, ok := strings.CutPrefix(line, "PWD="); ok {
				pwd = append(pwd, v)
			}
		}
		if len(pwd) != 1 || pwd[0] != dir {
			t.Errorf("env %q: PWD entries %q, want just %q", env, pwd, dir)
		}
	}
	// Without dir: this process's working directory.
	cwd, _ := os.Getwd()
	if out, err := run("/bin/sh", []string{"-c", "pwd -P"}, runOpts{}); err != nil || strings.TrimSpace(string(out)) != physical(t, cwd) {
		t.Errorf("run without dir: %q, %v; want %q", out, err, cwd)
	}
}

func TestDetachedDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if got := detachedDir(); got != home {
		t.Errorf("detachedDir() = %q, want %q", got, home)
	}
	file := filepath.Join(home, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"", "relative", filepath.Join(home, "missing"), file} {
		t.Setenv("HOME", h)
		if got := detachedDir(); got != "/" {
			t.Errorf("HOME=%q: detachedDir() = %q, want /", h, got)
		}
	}
}
