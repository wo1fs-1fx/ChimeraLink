package platform

import (
	"strings"
)

// Helpers for freedesktop.org Desktop Entry files (.desktop), used by the Linux
// integration. They are pure functions so they can be tested on every OS.

// desktopReserved lists the characters that force an Exec argument to be quoted
// (Desktop Entry Specification, "The Exec key").
const desktopReserved = " \t\n\"'\\><~|&;$*?#()`"

// desktopExecArg quotes one argument for an Exec key: literal '%' becomes "%%"; an
// argument containing reserved characters (or an empty one) is enclosed in double
// quotes with '"', '`', '$' and '\' escaped by a backslash. The result must still be
// escaped with desktopValue when written to a file.
func desktopExecArg(arg string) string {
	arg = strings.ReplaceAll(arg, "%", "%%")
	if arg != "" && !strings.ContainsAny(arg, desktopReserved) {
		return arg
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range arg {
		switch r {
		case '"', '`', '$', '\\':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('"')
	return b.String()
}

// desktopExec builds an Exec value from literal arguments followed by optional field
// codes (such as "%u" or "%F"), which are appended unquoted.
func desktopExec(args []string, fieldCodes ...string) string {
	parts := make([]string, 0, len(args)+len(fieldCodes))
	for _, a := range args {
		parts = append(parts, desktopExecArg(a))
	}
	parts = append(parts, fieldCodes...)
	return strings.Join(parts, " ")
}

// desktopValue escapes a value of type string/localestring for a .desktop file:
// backslash, newline, tab and carriage return become "\\", "\n", "\t", "\r", and a
// leading space becomes "\s". (Per the specification this string-level escaping is
// applied on top of Exec quoting, so a literal backslash inside a quoted Exec argument
// ends up as four backslashes.)
func desktopValue(s string) string {
	var b strings.Builder
	for i, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		case ' ':
			if i == 0 {
				b.WriteString(`\s`)
			} else {
				b.WriteByte(' ')
			}
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// desktopUnescape reverses desktopValue.
func desktopUnescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '\\' || i+1 == len(s) {
			b.WriteByte(c)
			continue
		}
		i++
		switch s[i] {
		case 's':
			b.WriteByte(' ')
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case '\\':
			b.WriteByte('\\')
		default:
			b.WriteByte('\\')
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// parseDesktopExec splits an Exec value (as stored in the file) into arguments,
// reversing desktopValue and desktopExecArg. Field codes are returned as-is (e.g.
// "%u"). ok is false for unterminated quotes.
func parseDesktopExec(value string) (args []string, ok bool) {
	s := desktopUnescape(value)
	var cur strings.Builder
	inQuotes, have := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inQuotes && c == '\\' && i+1 < len(s) && strings.IndexByte("\"`$\\", s[i+1]) >= 0:
			i++
			cur.WriteByte(s[i])
		case c == '"':
			inQuotes = !inQuotes
			have = true
		case !inQuotes && (c == ' ' || c == '\t'):
			if have {
				args = append(args, strings.ReplaceAll(cur.String(), "%%", "%"))
				cur.Reset()
				have = false
			}
		default:
			cur.WriteByte(c)
			have = true
		}
	}
	if inQuotes {
		return nil, false
	}
	if have {
		args = append(args, strings.ReplaceAll(cur.String(), "%%", "%"))
	}
	return args, true
}

// desktopKV is one key=value line of a .desktop group.
type desktopKV struct{ key, value string }

// desktopGroup is a [group] of a .desktop file.
type desktopGroup struct {
	name    string
	entries []desktopKV
}

// renderDesktopFile serialises groups; every value is escaped with desktopValue.
func renderDesktopFile(groups ...desktopGroup) []byte {
	var b strings.Builder
	for i, g := range groups {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString("[" + g.name + "]\n")
		for _, kv := range g.entries {
			b.WriteString(kv.key + "=" + desktopValue(kv.value) + "\n")
		}
	}
	return []byte(b.String())
}

// parseDesktopGroup returns the raw (still escaped) key/value pairs of the named group
// of a .desktop file. Comments and blank lines are skipped; for duplicate keys the
// last one wins.
func parseDesktopGroup(content []byte, group string) map[string]string {
	kv := map[string]string{}
	in := false
	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSuffix(line, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || trimmed[0] == '#' {
			continue
		}
		if trimmed[0] == '[' {
			in = trimmed == "["+group+"]"
			continue
		}
		if !in {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		kv[strings.TrimSpace(k)] = strings.TrimLeft(v, " \t")
	}
	return kv
}

// ---------------------------------------------------------------------------------
// ChimeraLink entries (used by the Linux integration).

// appWindowClass is the window class (X11 WM_CLASS / Wayland app_id) given to the
// ChimeraLink app window (Chromium --class), matched by StartupWMClass in the launcher so
// the desktop shows the window under the ChimeraLink icon.
const appWindowClass = "ChimeraLink"

// mainDesktopEntry is the application launcher, also registered for chimeralink:// URLs.
// Launched from a menu it runs `<exe> open-url` without a URL.
func mainDesktopEntry(exe string) []byte {
	return renderDesktopFile(desktopGroup{name: "Desktop Entry", entries: []desktopKV{
		{"Type", "Application"},
		{"Version", "1.0"},
		{"Name", "ChimeraLink"},
		{"GenericName", "File Sharing"},
		{"Comment", "Send files, folders and text to nearby computers"},
		{"Exec", desktopExec([]string{exe, "open-url"}, "%u")},
		{"Icon", "chimeralink"},
		{"Terminal", "false"},
		{"StartupNotify", "false"},
		{"StartupWMClass", appWindowClass},
		{"Categories", "Network;FileTransfer;"},
		{"Keywords", "share;send;transfer;airdrop;nearby;"},
		{"MimeType", "x-scheme-handler/chimeralink;"},
	}})
}

// sendDesktopEntry is a hidden entry that makes "Send with ChimeraLink" appear in the file
// managers' "Open With" lists for any file or folder.
func sendDesktopEntry(exe string) []byte {
	return renderDesktopFile(desktopGroup{name: "Desktop Entry", entries: []desktopKV{
		{"Type", "Application"},
		{"Version", "1.0"},
		{"Name", "Send with ChimeraLink"},
		{"Comment", "Send to a nearby computer with ChimeraLink"},
		{"Exec", desktopExec([]string{exe, "send"}, "%F")},
		{"Icon", "chimeralink"},
		{"Terminal", "false"},
		{"NoDisplay", "true"},
		{"MimeType", "application/octet-stream;inode/directory;"},
	}})
}

// autostartEntry starts ChimeraLink hidden at login.
func autostartEntry(exe string) []byte {
	return renderDesktopFile(desktopGroup{name: "Desktop Entry", entries: []desktopKV{
		{"Type", "Application"},
		{"Version", "1.0"},
		{"Name", "ChimeraLink"},
		{"Comment", "Receive files from nearby computers"},
		{"Exec", desktopExec([]string{exe, "--background"})},
		{"Icon", "chimeralink"},
		{"Terminal", "false"},
		{"X-GNOME-Autostart-enabled", "true"},
	}})
}

// dolphinServiceMenu adds "Send with ChimeraLink" to Dolphin's context menu.
func dolphinServiceMenu(exe string) []byte {
	return renderDesktopFile(
		desktopGroup{name: "Desktop Entry", entries: []desktopKV{
			{"Type", "Service"},
			{"X-KDE-ServiceTypes", "KonqPopupMenu/Plugin"},
			{"MimeType", "all/all;"},
			{"Actions", "SendWithChimeraLink;"},
			{"X-KDE-Priority", "TopLevel"},
		}},
		desktopGroup{name: "Desktop Action SendWithChimeraLink", entries: []desktopKV{
			{"Name", "Send with ChimeraLink"},
			{"Icon", "chimeralink"},
			{"Exec", desktopExec([]string{exe, "send"}, "%F")},
		}},
	)
}

// fileManagerScript is the Nautilus/Nemo/Caja script. Files (Nautilus), Nemo and Caja
// put the selection in NAUTILUS_/NEMO_/CAJA_SCRIPT_SELECTED_FILE_PATHS, one absolute
// path per line, and also pass it as arguments: paths relative to the current folder,
// or URIs for items elsewhere (search results, Recent). The script uses the variable,
// unless it has more lines than there are arguments (a name with a line break), and
// otherwise the arguments made absolute against the current folder. Absolute paths
// cannot be mistaken for options. The result is handed to `<exe> send`.
func fileManagerScript(exe string) []byte {
	return []byte(`#!/bin/sh
# Installed by ChimeraLink: sends the selected files and folders to a nearby computer.
sel=${NAUTILUS_SCRIPT_SELECTED_FILE_PATHS:-${NEMO_SCRIPT_SELECTED_FILE_PATHS:-${CAJA_SCRIPT_SELECTED_FILE_PATHS:-}}}
use_args=1
if [ -n "$sel" ]; then
	set -f
	saved_ifs=$IFS
	IFS='
'
	lines=0
	for f in $sel; do
		lines=$((lines + 1))
	done
	if [ "$#" -eq 0 ] || [ "$lines" -le "$#" ]; then
		use_args=0
		set --
		for f in $sel; do
			case $f in
			/*) set -- "$@" "$f" ;;
			*) set -- "$@" "$PWD/$f" ;;
			esac
		done
	fi
	IFS=$saved_ifs
	set +f
fi
if [ "$use_args" -eq 1 ]; then
	n=$#
	while [ "$n" -gt 0 ]; do
		f=$1
		shift
		case $f in
		/*) ;;
		*) f=$PWD/$f ;;
		esac
		set -- "$@" "$f"
		n=$((n - 1))
	done
fi
exec ` + shellQuote(exe) + ` send "$@"
`)
}

// shellQuote quotes s for a POSIX shell (single quotes).
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// autostartTargets reports whether the autostart entry data is enabled and runs exe.
func autostartTargets(data []byte, exe string) bool {
	kv := parseDesktopGroup(data, "Desktop Entry")
	if strings.EqualFold(strings.TrimSpace(kv["Hidden"]), "true") ||
		strings.EqualFold(strings.TrimSpace(kv["X-GNOME-Autostart-enabled"]), "false") {
		return false
	}
	args, ok := parseDesktopExec(kv["Exec"])
	return ok && len(args) > 0 && samePath(args[0], exe)
}
