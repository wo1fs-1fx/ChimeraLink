// Command chimeralink is ChimeraLink: the core that runs on every computer (tray app, macOS
// shell backend or headless service) and its command-line interface for sending
// files, folders and text to nearby devices. See docs/SPEC.md §6.
package main

import (
	"os"
	"runtime"
	"strings"

	"chimeralink/internal/platform"
)

func init() {
	// The tray icon (Windows/Linux) must be driven from the main OS thread; this
	// keeps the main goroutine on it.
	runtime.LockOSThread()
}

func main() {
	args := os.Args[1:]
	if wantsConsole(args) {
		// Windows builds use -H windowsgui; attach to the parent console so output
		// of CLI commands is visible. No-op elsewhere.
		platform.AttachConsole()
	}
	os.Exit(newCLI(os.Stdout, os.Stderr).run(args))
}

// wantsConsole reports whether the invocation prints to the terminal: every
// subcommand does, the GUI app does not unless it is headless or verbose.
func wantsConsole(args []string) bool {
	cmd, rest := splitCommand(args)
	switch cmd {
	case "":
		return hasAnyFlag(args, "verbose", "v", "help", "h", "version")
	case "serve":
		return hasAnyFlag(rest, "headless", "verbose", "help", "h")
	}
	return true
}

// splitCommand returns the first non-flag argument (skipping global flags and the
// value of --config-dir) and the arguments after it.
func splitCommand(args []string) (string, []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			if i+1 < len(args) {
				return args[i+1], args[i+2:]
			}
			return "", nil
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			return a, args[i+1:]
		}
		if name := strings.TrimLeft(a, "-"); name == "config-dir" {
			i++ // skip the value
		}
	}
	return "", nil
}

// hasAnyFlag reports whether args contain one of the named flags (-x, --x, --x=v).
func hasAnyFlag(args []string, names ...string) bool {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "=")
		for _, n := range names {
			if name == n {
				return true
			}
		}
	}
	return false
}
