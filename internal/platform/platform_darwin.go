//go:build darwin

package platform

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"chimeralink/internal/protocol"
)

const currentOS = protocol.PlatformMac

// Absolute paths of the system tools used on macOS (a GUI-launched process may have a
// minimal $PATH).
const (
	toolOpen       = "/usr/bin/open"
	toolOsascript  = "/usr/bin/osascript"
	toolPbcopy     = "/usr/bin/pbcopy"
	toolPbpaste    = "/usr/bin/pbpaste"
	toolCaffeinate = "/usr/bin/caffeinate"
	toolScutil     = "/usr/sbin/scutil"
	toolSysctl     = "/usr/sbin/sysctl"
	toolPmset      = "/usr/bin/pmset"
	toolFirewall   = "/usr/libexec/ApplicationFirewall/socketfilterfw"
	toolPbs        = "/System/Library/CoreServices/pbs"
)

// utf8Env forces UTF-8 for pbcopy/pbpaste/osascript, which otherwise use the locale of
// the (possibly empty) environment to transcode text.
var utf8Env = []string{"LANG=en_US.UTF-8", "LC_ALL=en_US.UTF-8"}

// chromiumApps are the browsers whose --app mode gives a chromeless window.
var chromiumApps = []string{"Google Chrome", "Microsoft Edge", "Brave Browser"}

func deviceName() string {
	if out, err := run(toolScutil, []string{"--get", "ComputerName"}, runOpts{timeout: quickTimeout, env: utf8Env}); err == nil {
		if s := strings.TrimSpace(string(out)); s != "" {
			return s
		}
	}
	h, _ := os.Hostname()
	return strings.TrimSuffix(h, ".local")
}

func deviceKind() string {
	model := ""
	if out, err := run(toolSysctl, []string{"-n", "hw.model"}, runOpts{timeout: quickTimeout}); err == nil {
		model = strings.TrimSpace(string(out))
	}
	if strings.Contains(model, "MacBook") {
		return "laptop"
	}
	// Apple silicon laptops report identifiers like "Mac15,7": look for a battery.
	if out, err := run(toolPmset, []string{"-g", "batt"}, runOpts{timeout: quickTimeout}); err == nil && bytes.Contains(out, []byte("InternalBattery")) {
		return "laptop"
	}
	if model != "" {
		return "desktop"
	}
	return "unknown"
}

func defaultDownloadDir() string {
	home, err := homeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, "Downloads")
}

func configDir() (string, error) {
	home, err := homeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "Application Support", "ChimeraLink"), nil
}

func openAppWindow(u string) error {
	home, _ := homeDir()
	var lastErr error
	for _, name := range chromiumApps {
		for _, dir := range []string{"/Applications", filepath.Join(home, "Applications")} {
			app := filepath.Join(dir, name+".app")
			if !dirExists(app) {
				continue
			}
			_, err := run(toolOpen, []string{"-na", app, "--args", "--app=" + u, "--window-size=1000,720"}, runOpts{timeout: actionTimeout})
			if err == nil {
				return nil
			}
			lastErr = err
		}
	}
	if err := openURL(u); err != nil {
		if lastErr != nil {
			return lastErr
		}
		return err
	}
	return nil
}

func openURL(u string) error {
	_, err := run(toolOpen, []string{u}, runOpts{timeout: actionTimeout})
	return err
}

func reveal(p string) error {
	_, err := run(toolOpen, []string{"-R", p}, runOpts{timeout: actionTimeout})
	return err
}

func openPath(p string) error {
	_, err := run(toolOpen, []string{p}, runOpts{timeout: actionTimeout})
	return err
}

// osascriptRun runs an `on run argv` AppleScript; args are passed as argv after "--"
// so they can never be parsed as osascript options or become script source.
func osascriptRun(script string, timeoutOpts runOpts, args ...string) ([]byte, error) {
	argv := append([]string{"-e", script, "--"}, args...)
	timeoutOpts.env = append(timeoutOpts.env, utf8Env...)
	return run(toolOsascript, argv, timeoutOpts)
}

// asNotify shows a notification; argv = {title, body}.
const asNotify = `on run argv
	display notification (item 2 of argv) with title (item 1 of argv)
end run`

func notify(n Notification) error {
	_, err := osascriptRun(asNotify, runOpts{timeout: actionTimeout}, n.Title, n.Body)
	return err
}

func copyToClipboard(text string) error {
	_, err := run(toolPbcopy, nil, runOpts{timeout: actionTimeout, env: utf8Env, stdin: []byte(text)})
	return err
}

func readClipboard() (string, error) {
	out, err := run(toolPbpaste, nil, runOpts{timeout: actionTimeout, env: utf8Env, maxOut: maxClipboardBytes})
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// asPathHelpers are AppleScript handlers shared by the picker scripts: joinPaths
// returns the POSIX paths of a list of aliases, one per line, each escaped by esc
// (backslash, LF and CR become \\, \n and \r) so that no path can span lines.
const asPathHelpers = `
on joinPaths(theList)
	set out to ""
	repeat with f in theList
		set out to out & my esc(POSIX path of (contents of f)) & linefeed
	end repeat
	return out
end joinPaths

on esc(s)
	set saved to AppleScript's text item delimiters
	set AppleScript's text item delimiters to "\\"
	set parts to text items of s
	set AppleScript's text item delimiters to "\\\\"
	set s to parts as text
	set AppleScript's text item delimiters to linefeed
	set parts to text items of s
	set AppleScript's text item delimiters to "\\n"
	set s to parts as text
	set AppleScript's text item delimiters to return
	set parts to text items of s
	set AppleScript's text item delimiters to "\\r"
	set s to parts as text
	set AppleScript's text item delimiters to saved
	return s
end esc
`

// Picker scripts; argv = {prompt}. A cancelled dialog (error -128) returns "".
const (
	asPickFiles = `on run argv
	try
		activate
	end try
	try
		set picked to choose file with prompt (item 1 of argv) with multiple selections allowed
	on error number -128
		return ""
	end try
	return my joinPaths(picked)
end run
` + asPathHelpers

	asPickFolders = `on run argv
	try
		activate
	end try
	try
		set picked to choose folder with prompt (item 1 of argv) with multiple selections allowed
	on error number -128
		return ""
	end try
	return my joinPaths(picked)
end run
` + asPathHelpers

	asPickDirectory = `on run argv
	try
		activate
	end try
	try
		set picked to choose folder with prompt (item 1 of argv)
	on error number -128
		return ""
	end try
	return my joinPaths({picked})
end run
` + asPathHelpers
)

// runPicker runs a picker script and returns the chosen POSIX paths; a cancelled
// dialog yields (nil, nil).
func runPicker(script, prompt string) ([]string, error) {
	out, err := osascriptRun(script, runOpts{timeout: dialogTimeout, maxOut: maxPickerBytes}, prompt)
	if err != nil {
		if strings.Contains(stderrOf(err), "(-128)") {
			return nil, nil
		}
		return nil, err
	}
	return parsePickerOutput(out), nil
}

// parsePickerOutput decodes the output of joinPaths: one escaped POSIX path per line.
// Trailing slashes of folders are removed.
func parsePickerOutput(out []byte) []string {
	var paths []string
	for _, line := range splitLines(out, false) {
		p := unescapeLine(line)
		if len(p) > 1 {
			p = strings.TrimSuffix(p, "/")
		}
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths
}

func pickFiles() ([]string, error) {
	return runPicker(asPickFiles, "Choose files to send with ChimeraLink")
}

func pickFolders() ([]string, error) {
	return runPicker(asPickFolders, "Choose folders to send with ChimeraLink")
}

func pickDirectory(title string) (string, error) {
	paths, err := runPicker(asPickDirectory, title)
	if err != nil || len(paths) == 0 {
		return "", err
	}
	return paths[0], nil
}

func keepAwake(on bool) {
	awake.set(on, func() (*exec.Cmd, io.Closer, error) {
		// -i: prevent idle sleep; -w: exit automatically when this process exits.
		cmd := newCommand(toolCaffeinate, "-i", "-w", strconv.Itoa(os.Getpid()))
		if err := cmd.Start(); err != nil {
			return nil, nil, err
		}
		return cmd, nil, nil
	})
}

func installLocation() string { return "" }

func selfInstallWith(InstallOptions) (InstallResult, error) { return InstallResult{}, ErrUnsupported }

func uninstall() error { return ErrUnsupported }

// registerURLScheme is a no-op: the app bundle's Info.plist declares chimeralink://.
func registerURLScheme() error { return nil }

func repairFirewall() error { return ErrUnsupported }

// firewallBlockAllWarning is shown when the application firewall blocks all incoming
// connections.
const firewallBlockAllWarning = "The macOS firewall is set to block all incoming connections, so other devices can't send files to this Mac. Turn off “Block all incoming connections” in System Settings → Network → Firewall → Options."

func networkWarnings() []string {
	state, err := run(toolFirewall, []string{"--getglobalstate"}, runOpts{timeout: quickTimeout})
	if err != nil {
		return nil
	}
	if firewallBlocksAll(string(state), func() string {
		out, err := run(toolFirewall, []string{"--getblockall"}, runOpts{timeout: quickTimeout})
		if err != nil {
			return ""
		}
		return string(out)
	}) {
		return []string{firewallBlockAllWarning}
	}
	return nil
}

// firewallBlocksAll interprets `socketfilterfw --getglobalstate` output ("Firewall is
// enabled. (State = 1)") and, when the firewall is on, `--getblockall` output
// ("Firewall has block all state set to enabled." / older "Block all ENABLED!").
func firewallBlocksAll(globalState string, blockAll func() string) bool {
	gs := strings.ToLower(globalState)
	switch {
	case strings.Contains(gs, "state = 0"), strings.Contains(gs, "disabled"):
		return false
	case strings.Contains(gs, "state = 2"): // legacy "essential services only"
		return true
	}
	ba := strings.ToLower(blockAll())
	return strings.Contains(ba, "enabled") && !strings.Contains(ba, "disabled")
}

func attachConsole() {}
