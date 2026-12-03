package platform

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"

	"chimeralink/internal/protocol"
)

// Helpers for the Linux background service (a systemd user unit) and logind
// "lingering". They are pure functions so they can be tested on every OS.

// serviceUnitName is the systemd user unit of the ChimeraLink core service.
const serviceUnitName = "chimeralink.service"

// socketUnitName is the systemd user socket unit that holds the core's UI port
// (127.0.0.1:<ui port>) for the service: socket activation, docs/SPEC.md §8.1.
const socketUnitName = "chimeralink.socket"

// uiSocketFDName is chimeralink.socket's FileDescriptorName: systemd passes its listening
// socket to the service under this name in $LISTEN_FDNAMES.
const uiSocketFDName = "chimeralink-ui"

// serviceStartCommands are the commands that load, enable and start the service (and
// its socket); shown to the user when ChimeraLink cannot run them itself.
const serviceStartCommands = "systemctl --user daemon-reload && systemctl --user enable --now " + socketUnitName + " " + serviceUnitName

// serviceUnit returns the unit file running "<exe> serve --headless" (docs/SPEC.md
// §8.1). exe is written as "%h/<path inside home>" when it lies inside home, else as an
// absolute path; pass home "" to always write the absolute path. %h is the home
// directory of the user's service manager, so home should be passed only when it is
// that directory.
//
// Wants= and After= chimeralink.socket: whenever the service starts, systemd starts the
// socket first (if it isn't listening yet) and passes its listening socket to the
// service. Wants, not Requires: when the socket can't bind, the service still starts
// and binds a port itself.
func serviceUnit(exe, home string) ([]byte, error) {
	execPath, err := systemdExecPath(exe, home)
	if err != nil {
		return nil, err
	}
	return []byte("[Unit]\n" +
		"Description=ChimeraLink file sharing\n" +
		"After=network-online.target\n" +
		"Wants=network-online.target\n" +
		"Wants=" + socketUnitName + "\n" +
		"After=" + socketUnitName + "\n" +
		"[Service]\n" +
		"Type=simple\n" +
		"ExecStart=" + execPath + " serve --headless\n" +
		"Restart=on-failure\n" +
		"RestartSec=3\n" +
		"[Install]\n" +
		"WantedBy=default.target\n"), nil
}

// socketUnit returns chimeralink.socket (docs/SPEC.md §8.1) for the UI port port: systemd
// listens on 127.0.0.1:<port> and hands the listening socket to chimeralink.service
// (LISTEN_FDS, named uiSocketFDName in LISTEN_FDNAMES). The port stays bound while the
// service restarts, crashes or is updated, so no other program (another account's
// included) can take it over meanwhile; connections wait in the backlog. A port outside
// 1–65535 means protocol.DefaultUIPort.
func socketUnit(port int) []byte {
	if port < 1 || port > 65535 {
		port = protocol.DefaultUIPort
	}
	return []byte("[Unit]\n" +
		"Description=ChimeraLink window and command-line port\n" +
		"[Socket]\n" +
		"ListenStream=127.0.0.1:" + strconv.Itoa(port) + "\n" +
		"FileDescriptorName=" + uiSocketFDName + "\n" +
		"NoDelay=true\n" +
		"[Install]\n" +
		"WantedBy=sockets.target\n")
}

// uiPortFromConfig returns the UI port that a config.json document (data) asks for:
// its ui_port when that is 1–65535, else protocol.DefaultUIPort. This is the port a
// core started without --ui-port prefers, and it reads the file the same way
// (config.Settings.UIPort, encoding/json): a missing, null, mistyped or out-of-range
// ui_port, a corrupt file or a document that isn't an object all mean the default.
func uiPortFromConfig(data []byte) int {
	var s struct {
		UIPort int `json:"ui_port"`
	}
	if err := json.Unmarshal(data, &s); err != nil {
		// A field of the wrong type is skipped and the rest still decoded (the
		// config package does the same); anything else is a corrupt file.
		var typeErr *json.UnmarshalTypeError
		if !errors.As(err, &typeErr) || typeErr.Field == "" {
			return protocol.DefaultUIPort
		}
	}
	if s.UIPort < 1 || s.UIPort > 65535 {
		return protocol.DefaultUIPort
	}
	return s.UIPort
}

// systemdExecPath formats the absolute path exe as the program word of an ExecStart=
// line: '%' is doubled (specifier escape), a path inside home starts with "%h/", and a
// word containing a space is double-quoted. systemd refuses executable paths with
// quotes, backslashes or control characters, so those are an error.
func systemdExecPath(exe, home string) (string, error) {
	if !strings.HasPrefix(exe, "/") {
		return "", fmt.Errorf("%q is not an absolute path", exe)
	}
	for _, r := range exe {
		if r < ' ' || r == 0x7f || r == '"' || r == '\'' || r == '\\' {
			return "", fmt.Errorf("the path %q contains characters a systemd unit cannot use", exe)
		}
	}
	exe = path.Clean(exe)
	word := strings.ReplaceAll(exe, "%", "%%")
	if home != "" && strings.HasPrefix(home, "/") {
		if home = path.Clean(home); home != "/" {
			if rel, ok := strings.CutPrefix(exe, home+"/"); ok && rel != "" {
				word = "%h/" + strings.ReplaceAll(rel, "%", "%%")
			}
		}
	}
	if strings.ContainsRune(word, ' ') {
		word = `"` + word + `"`
	}
	return word, nil
}

// parseServiceActive interprets `systemctl --user is-active <unit>` output: true for
// "active", "activating" and "reloading" (running or starting). systemctl prints the
// state even when it exits with a non-zero status.
func parseServiceActive(out []byte) bool {
	for _, line := range splitLines(out, true) {
		switch strings.TrimSpace(line) {
		case "active", "activating", "reloading":
			return true
		case "":
			continue
		}
		return false
	}
	return false
}

// parseLinger interprets `loginctl show-user <user> --property=Linger --value` output
// ("yes" or "no"; without --value support systemd prints "Linger=yes"). ok is false
// when the output is neither.
func parseLinger(out []byte) (enabled, ok bool) {
	v := strings.TrimSpace(string(out))
	v = strings.TrimSpace(strings.TrimPrefix(v, "Linger="))
	switch v {
	case "yes":
		return true, true
	case "no":
		return false, true
	}
	return false, false
}

// lingerNote tells the user how to turn on lingering for user ("" = unknown, written
// as $USER).
func lingerNote(user string) string {
	who := "$USER"
	if user != "" {
		who = user
		for i := 0; i < len(user); i++ {
			if !isUnreserved(user[i]) || user[i] == '~' {
				who = shellQuote(user)
				break
			}
		}
	}
	return "Run: sudo loginctl enable-linger " + who + " so ChimeraLink can receive when nobody is logged in"
}

// oneLine joins the lines of a helper's message into one line (at most max runes).
func oneLine(s string, max int) string {
	return truncateRunes(strings.Join(strings.Fields(s), " "), max)
}
