//go:build unix

package platform

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The file-manager script ("Send with ChimeraLink"), run by /bin/sh with a fake chimeralink
// that stores each argument in its own file (arguments may contain line breaks).

// fakeChimeraLink writes a fake chimeralink into dir and returns its path and a function that
// reads back the arguments of its last run.
func fakeChimeraLink(t *testing.T, dir string) (string, func() []string) {
	t.Helper()
	out := filepath.Join(dir, "out")
	fake := filepath.Join(dir, "fake chimeralink's bin") // quoting of the exec line
	script := "#!/bin/sh\nrm -rf \"$CHIMERALINK_FAKE_OUT\"; mkdir \"$CHIMERALINK_FAKE_OUT\" || exit 1\n" +
		"i=0\nfor a do\n\ti=$((i + 1))\n\tprintf '%s' \"$a\" > \"$CHIMERALINK_FAKE_OUT/arg.$i\"\ndone\n" +
		"printf '%s' \"$i\" > \"$CHIMERALINK_FAKE_OUT/argc\"\n"
	if err := writeFileAtomic(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CHIMERALINK_FAKE_OUT", out)
	return fake, func() []string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(out, "argc"))
		if err != nil {
			t.Fatalf("fake chimeralink did not run: %v", err)
		}
		n, _ := strconv.Atoi(string(data))
		args := make([]string, n)
		for i := range args {
			b, err := os.ReadFile(filepath.Join(out, "arg."+strconv.Itoa(i+1)))
			if err != nil {
				t.Fatal(err)
			}
			args[i] = string(b)
		}
		return args
	}
}

// runFileManagerScript runs the generated script with /bin/sh in cwd with the given
// extra environment and arguments, and returns what the fake chimeralink received.
func runFileManagerScript(t *testing.T, cwd string, env []string, args ...string) []string {
	t.Helper()
	dir := t.TempDir()
	fake, got := fakeChimeraLink(t, dir)
	script := filepath.Join(dir, "Send with ChimeraLink")
	if err := writeFileAtomic(script, fileManagerScript(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", append([]string{script}, args...)...)
	cmd.Dir = cwd
	// A clean environment: no selection variables from the outside.
	cmd.Env = append([]string{"PATH=/usr/bin:/bin", "PWD=" + cwd, "CHIMERALINK_FAKE_OUT=" + os.Getenv("CHIMERALINK_FAKE_OUT")}, env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("script: %v: %s", err, out)
	}
	return got()
}

func TestFileManagerScriptSelectionVariable(t *testing.T) {
	cwd := t.TempDir()
	odd := []string{
		"/data/My Files/a b.txt",
		"/data/-rf",
		`/data/it's "quoted" $HOME \n *.txt`,
		"/data/  leading and trailing spaces  ",
		"/data/tab\there",
	}
	sel := strings.Join(odd, "\n") + "\n" // Nautilus ends every path with a newline
	want := append([]string{"send"}, odd...)

	// Nautilus passes relative names (or URIs) as arguments too; the variable wins.
	args := []string{"a b.txt", "-rf", "x", "y", "file:///data/tab%09here"}
	if got := runFileManagerScript(t, cwd, []string{"NAUTILUS_SCRIPT_SELECTED_FILE_PATHS=" + sel}, args...); !slices.Equal(got, want) {
		t.Errorf("Nautilus variable: got %q\nwant %q", got, want)
	}
	// No arguments at all: the variable alone.
	if got := runFileManagerScript(t, cwd, []string{"NAUTILUS_SCRIPT_SELECTED_FILE_PATHS=" + sel}); !slices.Equal(got, want) {
		t.Errorf("variable without arguments: got %q\nwant %q", got, want)
	}
	// Nemo and Caja set their own variables.
	for _, name := range []string{"NEMO_SCRIPT_SELECTED_FILE_PATHS", "CAJA_SCRIPT_SELECTED_FILE_PATHS"} {
		if got := runFileManagerScript(t, cwd, []string{name + "=" + sel}, args...); !slices.Equal(got, want) {
			t.Errorf("%s: got %q\nwant %q", name, got, want)
		}
	}
	// Nautilus' variable is preferred over the others; a relative entry is resolved.
	env := []string{"NEMO_SCRIPT_SELECTED_FILE_PATHS=/nemo/x\n", "NAUTILUS_SCRIPT_SELECTED_FILE_PATHS=/naut/x\nrel/y\n"}
	if got := runFileManagerScript(t, cwd, env, "x", "y"); !slices.Equal(got, []string{"send", "/naut/x", cwd + "/rel/y"}) {
		t.Errorf("preference: got %q", got)
	}
}

func TestFileManagerScriptArgumentsFallback(t *testing.T) {
	cwd := t.TempDir()
	args := []string{"a b.txt", "new\nline.txt", "-rf", "/abs/path with space", "sub/dir", " lead", "*"}
	want := []string{"send", cwd + "/a b.txt", cwd + "/new\nline.txt", cwd + "/-rf", "/abs/path with space", cwd + "/sub/dir", cwd + "/ lead", cwd + "/*"}
	if got := runFileManagerScript(t, cwd, nil, args...); !slices.Equal(got, want) {
		t.Errorf("arguments: got %q\nwant %q", got, want)
	}
	// An empty variable counts as unset.
	if got := runFileManagerScript(t, cwd, []string{"NAUTILUS_SCRIPT_SELECTED_FILE_PATHS="}, args...); !slices.Equal(got, want) {
		t.Errorf("empty variable: got %q\nwant %q", got, want)
	}
	// A name with a line break makes the variable ambiguous (more lines than selected
	// items): the arguments are used instead.
	sel := cwd + "/plain.txt\n" + cwd + "/new\nline.txt\n"
	if got := runFileManagerScript(t, cwd, []string{"NAUTILUS_SCRIPT_SELECTED_FILE_PATHS=" + sel}, "plain.txt", "new\nline.txt"); !slices.Equal(got, []string{"send", cwd + "/plain.txt", cwd + "/new\nline.txt"}) {
		t.Errorf("ambiguous variable: got %q", got)
	}
	// Nothing selected.
	if got := runFileManagerScript(t, cwd, nil); !slices.Equal(got, []string{"send"}) {
		t.Errorf("no selection: got %q", got)
	}
}
