package platform

import (
	"os/exec"
	"runtime"
	"slices"
	"testing"
)

func TestSetDir(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("x")
	setDir(cmd, dir)
	if cmd.Dir != dir || cmd.Env != nil {
		t.Fatalf("nil Env: Dir %q, Env %q (exec sets PWD itself)", cmd.Dir, cmd.Env)
	}
	cmd = exec.Command("x")
	cmd.Env = []string{"A=1", "PWD=/old"}
	setDir(cmd, dir)
	want := []string{"A=1", "PWD=/old", "PWD=" + dir} // the last entry wins
	if runtime.GOOS == "windows" {
		want = want[:2]
	}
	if cmd.Dir != dir || !slices.Equal(cmd.Env, want) {
		t.Fatalf("explicit Env: Dir %q, Env %q; want %q", cmd.Dir, cmd.Env, want)
	}
	cmd = exec.Command("x")
	cmd.Env = []string{"A=1"}
	setDir(cmd, "")
	if cmd.Dir != "" || !slices.Equal(cmd.Env, []string{"A=1"}) {
		t.Fatalf("empty dir changed the command: Dir %q, Env %q", cmd.Dir, cmd.Env)
	}
}

func TestProgramName(t *testing.T) {
	for _, tt := range []struct {
		path string
		args []string
		want string
	}{
		{"/usr/bin/systemd-run", []string{"--user", "--scope", "--quiet", "--collect", "--", "/usr/bin/xdg-open", "/home/a/x.pdf"}, "xdg-open"},
		{"/usr/bin/systemd-run", []string{"--user", "--scope", "--quiet", "--collect", "--description=ChimeraLink", "--expand-environment=no", "--", "/usr/bin/wl-copy"}, "wl-copy"},
		{"/usr/bin/systemd-run", []string{"--user", "--scope", "--", "/opt/google/chrome/chrome", "--", "x"}, "chrome"},
		{"/usr/bin/systemd-run", []string{"--version"}, "systemd-run"},
		{"/usr/bin/systemd-run", []string{"--user", "--"}, "systemd-run"},
		{"/usr/bin/xdg-open", []string{"--", "/home/a/x.pdf"}, "xdg-open"},
		{"wl-copy", nil, "wl-copy"},
	} {
		if got := programName(tt.path, tt.args); got != tt.want {
			t.Errorf("programName(%q, %q) = %q, want %q", tt.path, tt.args, got, tt.want)
		}
	}
}
