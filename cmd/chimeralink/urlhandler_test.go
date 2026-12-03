package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"chimeralink/internal/platform"
)

// windowsCommandLineToArgv splits a Windows command line the way a Go program such as
// chimeralink.exe gets its os.Args. Copied from the Go standard library
// (commandLineToArgv, readNextArg and appendBSBytes in os/exec_windows.go, go1.27.4):
// Copyright 2009 The Go Authors, BSD-style license (see THIRD_PARTY_NOTICES.md).
func windowsCommandLineToArgv(cmd string) []string {
	appendBSBytes := func(b []byte, n int) []byte {
		for ; n > 0; n-- {
			b = append(b, '\\')
		}
		return b
	}
	readNextArg := func(cmd string) (arg []byte, rest string) {
		var b []byte
		var inquote bool
		var nslash int
		for ; len(cmd) > 0; cmd = cmd[1:] {
			c := cmd[0]
			switch c {
			case ' ', '\t':
				if !inquote {
					return appendBSBytes(b, nslash), cmd[1:]
				}
			case '"':
				b = appendBSBytes(b, nslash/2)
				if nslash%2 == 0 {
					// use "Prior to 2008" rule from
					// http://daviddeley.com/autohotkey/parameters/parameters.htm
					// section 5.2 to deal with double double quotes
					if inquote && len(cmd) > 1 && cmd[1] == '"' {
						b = append(b, c)
						cmd = cmd[1:]
					}
					inquote = !inquote
				} else {
					b = append(b, c)
				}
				nslash = 0
				continue
			case '\\':
				nslash++
				continue
			}
			b = appendBSBytes(b, nslash)
			nslash = 0
			b = append(b, c)
		}
		return appendBSBytes(b, nslash), ""
	}
	var args []string
	for len(cmd) > 0 {
		if cmd[0] == ' ' || cmd[0] == '\t' {
			cmd = cmd[1:]
			continue
		}
		var arg []byte
		arg, cmd = readNextArg(cmd)
		args = append(args, string(arg))
	}
	return args
}

// TestURLHandlerLinkCantAddOptions: Windows runs the command registered for
// chimeralink:// links (platform.URLHandlerCommand, `"<exe>" open-url -- "%1"`) with
// the clicked link in place of %1 exactly as it is, and chimeralink.exe splits that
// command line itself. A link holding a double quote ends the quoted argument and adds
// arguments of its own, for example --config-dir with a folder someone prepared. After
// "--" those are positional arguments, and open-url takes one link and refuses more:
// such a link exits 2 without starting a core, while a plain link still opens
// ChimeraLink (one core, in the folder the environment names). The command runs
// through the real CLI with its fake system integration, which only records the cores
// it would start.
func TestURLHandlerLinkCantAddOptions(t *testing.T) {
	// The plain link uses the default configuration folder: a temporary one, never that
	// of a ChimeraLink running on this computer (whose core it would find and call).
	cfg := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CHIMERALINK_HOME", cfg)
	const exe = `C:\Users\Morgan\AppData\Local\Programs\ChimeraLink\ChimeraLink.exe`
	command := platform.URLHandlerCommand(exe)
	if strings.Count(command, "%1") != 1 || !strings.HasSuffix(command, `"%1"`) {
		t.Fatalf("registered command %q: the link must be its last, quoted argument", command)
	}
	prepared := filepath.Join(t.TempDir(), "prepared-config")
	if err := os.MkdirAll(prepared, 0o700); err != nil {
		t.Fatal(err)
	}
	click := func(link string) (argv []string, code int, cores []string, stderr string) {
		t.Helper()
		argv = windowsCommandLineToArgv(strings.Replace(command, "%1", link, 1))
		if len(argv) < 2 || argv[0] != exe {
			t.Fatalf("link %q: the command line splits into %q", link, argv)
		}
		argv = argv[1:]
		c, _, errOut, f := newTestCLI(t, "windows")
		code = c.run(argv)
		for _, o := range f.snapshot().cores {
			cores = append(cores, o.ConfigDir)
		}
		return argv, code, cores, strings.TrimSpace(errOut.String())
	}

	for _, link := range []string{
		`chimeralink://open" --config-dir "` + prepared,
		`chimeralink://open" --config-dir=` + prepared + ` "`,
		`chimeralink://open" -- --config-dir "` + prepared,
		`chimeralink://reveal/0123456789abcdef0123456789abcdef" --background --config-dir "` + prepared,
		`chimeralink://open" --verbose "x`,
	} {
		argv, code, cores, stderr := click(link)
		if code != exitUsage || len(cores) != 0 {
			t.Errorf("link %q → %q: exit %d, cores started with config folders %q (stderr %q); want exit 2 and no core",
				link, argv, code, cores, stderr)
		}
		if slices.Contains(cores, prepared) {
			t.Errorf("link %q chose the config folder", link)
		}
	}

	argv, code, cores, stderr := click("chimeralink://open")
	if !slices.Equal(argv, []string{"open-url", "--", "chimeralink://open"}) || code != exitOK || !slices.Equal(cores, []string{cfg}) {
		t.Errorf("chimeralink://open → %q: exit %d, cores %q (stderr %q); want exit 0 and one core in %s", argv, code, cores, stderr, cfg)
	}
}
