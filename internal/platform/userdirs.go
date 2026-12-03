package platform

import (
	"path/filepath"
	"strings"
)

// parseUserDirs returns the directory configured for name (e.g. "DOWNLOAD") in the
// contents of an xdg-user-dirs file (~/.config/user-dirs.dirs), following the parser
// of xdg-user-dir-lookup: lines `XDG_<NAME>_DIR="$HOME/sub"` or `XDG_<NAME>_DIR="/abs"`,
// backslash escapes inside the quotes, the last matching line wins. Values that are
// neither $HOME-relative nor absolute are ignored. It returns "" when nothing usable is
// configured, and also when the directory is $HOME itself (which xdg-user-dirs uses to
// mean "disabled").
func parseUserDirs(content []byte, home, name string) string {
	key := "XDG_" + name + "_DIR"
	result := ""
	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimLeft(strings.TrimSuffix(line, "\r"), " \t")
		rest, ok := strings.CutPrefix(line, key)
		if !ok {
			continue
		}
		rest = strings.TrimLeft(rest, " \t")
		rest, ok = strings.CutPrefix(rest, "=")
		if !ok {
			continue
		}
		rest = strings.TrimLeft(rest, " \t")
		rest, ok = strings.CutPrefix(rest, `"`)
		if !ok {
			continue
		}
		relative := false
		switch {
		case strings.HasPrefix(rest, "$HOME/"):
			rest, relative = rest[len("$HOME/"):], true
		case strings.HasPrefix(rest, `$HOME"`):
			rest, relative = rest[len("$HOME"):], true
		case strings.HasPrefix(rest, "/"):
		default:
			continue
		}
		var b strings.Builder
		for i := 0; i < len(rest) && rest[i] != '"'; i++ {
			c := rest[i]
			if c == '\\' && i+1 < len(rest) {
				i++
				c = rest[i]
			}
			b.WriteByte(c)
		}
		dir := b.String()
		if relative {
			dir = filepath.Join(home, dir)
		}
		result = filepath.Clean(dir)
	}
	if result == "" || result == filepath.Clean(home) {
		return ""
	}
	return result
}
