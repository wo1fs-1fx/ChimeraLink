package platform

import (
	"slices"
	"strings"
	"testing"
)

// goCommandLineToArgv splits a Windows command line the way a Go program such as
// chimeralink.exe gets its os.Args. Copied from the Go standard library
// (commandLineToArgv, readNextArg and appendBSBytes in os/exec_windows.go, go1.27.4):
// Copyright 2009 The Go Authors, BSD-style license (see THIRD_PARTY_NOTICES.md).
func goCommandLineToArgv(cmd string) []string {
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

// msvcCommandLineToArgv splits a command line by the rules of CommandLineToArgvW and
// the Microsoft C runtime since 2008, which read "" inside quotes differently from Go:
// 2n backslashes and a quote are n backslashes and a quote toggle, 2n+1 backslashes and
// a quote are n backslashes and a literal quote, other backslashes are literal, "" inside
// quotes is a literal quote (quoting goes on), and blanks outside quotes separate.
func msvcCommandLineToArgv(cmd string) []string {
	var args []string
	var b strings.Builder
	inQuote, have := false, false
	for i := 0; i < len(cmd); i++ {
		switch c := cmd[i]; {
		case c == '\\':
			n := 0
			for i < len(cmd) && cmd[i] == '\\' {
				n++
				i++
			}
			if i < len(cmd) && cmd[i] == '"' {
				b.WriteString(strings.Repeat(`\`, n/2))
				if n%2 == 1 {
					b.WriteByte('"')
				} else {
					inQuote = !inQuote
				}
			} else {
				b.WriteString(strings.Repeat(`\`, n))
				i--
			}
			have = true
		case c == '"':
			if inQuote && i+1 < len(cmd) && cmd[i+1] == '"' {
				b.WriteByte('"')
				i++
			} else {
				inQuote = !inQuote
			}
			have = true
		case (c == ' ' || c == '\t') && !inQuote:
			if have {
				args = append(args, b.String())
				b.Reset()
				have = false
			}
		default:
			b.WriteByte(c)
			have = true
		}
	}
	if have {
		args = append(args, b.String())
	}
	return args
}

// TestURLHandlerCommandKeepsLinksPositional: Windows substitutes a clicked
// chimeralink:// link for %1 in the registered command line, as it is, and the program
// splits the line itself. Whatever the link holds (quotes that close the argument,
// spaces, backslashes, its own "--"), every argument it produces must come after "--",
// where chimeralink reads no options: no link can make the core use another settings
// folder (--config-dir) or add any other option. Both Go's splitter (what
// chimeralink.exe uses) and the Windows/C runtime rules are checked.
func TestURLHandlerCommandKeepsLinksPositional(t *testing.T) {
	splitters := map[string]func(string) []string{"Go": goCommandLineToArgv, "MSVC": msvcCommandLineToArgv}
	exes := []string{
		`C:\Users\Morgan\AppData\Local\Programs\ChimeraLink\ChimeraLink.exe`,
		`C:\Program Files\ChimeraLink\ChimeraLink.exe`,
	}
	plain := []string{"chimeralink://open", "chimeralink://reveal/" + strings.Repeat("0123456789abcdef", 2)}
	hostile := []string{
		`chimeralink://open" --config-dir "C:\Users\Public\cl`,
		`chimeralink://open" --config-dir "\\attacker\share\cl`,
		`chimeralink://open" --config-dir=\\attacker\share\cl "`,
		`chimeralink://open" -- --config-dir "x`,
		`chimeralink://open"" --config-dir ""x`,
		`chimeralink://open\" --config-dir \"x`,
		`chimeralink://open\\" --verbose --background "x`,
		"chimeralink://open\"\t--config-dir\tx",
		`chimeralink://open\`,
		`"`,
		`" "`,
	}
	for _, exe := range exes {
		line := URLHandlerCommand(exe)
		if strings.Count(line, "%1") != 1 || !strings.HasSuffix(line, `"%1"`) {
			t.Fatalf("URLHandlerCommand(%q) = %q: the link must be the last, quoted argument", exe, line)
		}
		for name, split := range splitters {
			for _, link := range slices.Concat(plain, hostile) {
				argv := split(strings.Replace(line, "%1", link, 1))
				if len(argv) < 3 || argv[0] != exe || argv[1] != "open-url" || argv[2] != "--" {
					t.Errorf("%s split of %q:\n  argv %q\n  want %q, \"open-url\", \"--\", then only what the link adds", name, line, argv, exe)
					continue
				}
				if slices.Contains(plain, link) && !slices.Equal(argv[3:], []string{link}) {
					t.Errorf("%s split: link %q arrives as %q", name, link, argv[3:])
				}
			}
		}
	}
}
