package platform

import (
	"encoding/base64"
	"encoding/binary"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// sanitizeText makes untrusted text safe to hand to notification and dialog APIs:
// invalid UTF-8 is replaced, CR LF / CR / U+2028 / U+2029 become LF, other control
// characters and bidirectional overrides/isolates are dropped, surrounding whitespace
// is trimmed and the result is cut to maxRunes runes (ending in "…") when maxRunes > 0.
func sanitizeText(s string, maxRunes int) string {
	s = strings.ToValidUTF8(s, "�")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t':
		case r == '\r' || r == '\u2028' || r == '\u2029':
			r = '\n'
		case unicode.IsControl(r), isBidiControl(r):
			continue
		}
		b.WriteRune(r)
	}
	return truncateRunes(strings.TrimSpace(b.String()), maxRunes)
}

// isBidiControl reports whether r is a bidirectional embedding, override or isolate
// character, which could make a file name like "exe.txt" display reversed.
func isBidiControl(r rune) bool {
	return (r >= '\u202a' && r <= '\u202e') || (r >= '\u2066' && r <= '\u2069')
}

// truncateRunes cuts s to at most max runes, replacing the last kept rune with "…"
// when it had to cut. max <= 0 means no limit.
func truncateRunes(s string, max int) string {
	if max <= 0 {
		return s
	}
	n := 0
	for i := range s {
		if n == max-1 {
			if utf8.RuneCountInString(s[i:]) > 1 {
				return s[:i] + "…"
			}
			return s
		}
		n++
	}
	return s
}

// singleLine replaces line breaks and tabs with spaces and collapses runs of spaces.
func singleLine(s string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return ' '
		}
		return r
	}, s)), " ")
}

// markupEscape escapes text for the Pango-like markup subset that notification daemons
// interpret in notification bodies.
func markupEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// encodePowerShell returns script encoded for powershell.exe -EncodedCommand:
// base64 of the UTF-16LE encoding.
func encodePowerShell(script string) string {
	units := utf16.Encode([]rune(script))
	buf := make([]byte, 2*len(units))
	for i, u := range units {
		binary.LittleEndian.PutUint16(buf[2*i:], u)
	}
	return base64.StdEncoding.EncodeToString(buf)
}

// fileURI returns a file:// URI for the absolute slash-separated path p. Every byte
// except unreserved characters and '/' is percent-encoded, so the result contains no
// commas (dbus-send array separators), spaces or quotes.
func fileURI(p string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len("file://") + 3*len(p))
	b.WriteString("file://")
	for i := 0; i < len(p); i++ {
		c := p[i]
		if isUnreserved(c) || c == '/' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&15])
	}
	return b.String()
}

// isUnreserved reports whether c is an RFC 3986 unreserved character.
func isUnreserved(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' ||
		c == '-' || c == '.' || c == '_' || c == '~'
}

// splitLines splits helper output into non-empty lines. When stripCR is set a trailing
// "\r" is removed from each line (Windows output).
func splitLines(out []byte, stripCR bool) []string {
	var lines []string
	for _, l := range strings.Split(string(out), "\n") {
		if stripCR {
			l = strings.TrimSuffix(l, "\r")
		}
		if l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// unescapeLine reverses the escaping applied by the AppleScript `esc` handler:
// "\\" → "\", "\n" → LF, "\r" → CR. Unknown escapes are kept verbatim.
func unescapeLine(s string) string {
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
		switch s[i+1] {
		case '\\':
			b.WriteByte('\\')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		default:
			b.WriteByte('\\')
			b.WriteByte(s[i+1])
		}
		i++
	}
	return b.String()
}

// envFileValue returns the value of key in an environment-style file such as
// /etc/machine-info (KEY=value lines; values may be single- or double-quoted with
// backslash escapes inside double quotes). Returns "" when absent.
func envFileValue(content []byte, key string) string {
	value := ""
	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) != key {
			continue
		}
		value = unquoteEnvValue(strings.TrimSpace(v))
	}
	return value
}

// unquoteEnvValue removes shell-style quotes from an env-file value.
func unquoteEnvValue(v string) string {
	if len(v) == 0 {
		return ""
	}
	switch v[0] {
	case '\'':
		if end := strings.IndexByte(v[1:], '\''); end >= 0 {
			return v[1 : 1+end]
		}
		return v[1:]
	case '"':
		var b strings.Builder
		for i := 1; i < len(v); i++ {
			c := v[i]
			if c == '"' {
				break
			}
			if c == '\\' && i+1 < len(v) && strings.IndexByte("\\\"$`\n", v[i+1]) >= 0 {
				i++
				c = v[i]
			}
			b.WriteByte(c)
		}
		return b.String()
	default:
		return v
	}
}

// URLHandlerCommand is the command line Windows runs for a chimeralink:// link
// (HKCU\Software\Classes\chimeralink\shell\open\command). Windows puts the link in
// place of %1 as it is, and the program splits the command line itself, so a link
// holding a double quote ends the quoted argument and can add arguments of its own.
// "--" before it ends the options: whatever a link adds stays a positional argument
// (open-url takes one chimeralink:// URL and refuses more), never an option such as
// --config-dir.
func URLHandlerCommand(exe string) string {
	return `"` + exe + `" open-url -- "%1"`
}

// firstCommandToken returns the program of a Windows-style command line such as
// `"C:\Program Files\ChimeraLink\ChimeraLink.exe" --background` (quoted) or
// `C:\ChimeraLink\ChimeraLink.exe --background`.
func firstCommandToken(cmdline string) string {
	s := strings.TrimSpace(cmdline)
	if rest, ok := strings.CutPrefix(s, `"`); ok {
		if end := strings.IndexByte(rest, '"'); end >= 0 {
			return rest[:end]
		}
		return rest
	}
	if i := strings.IndexAny(s, " \t"); i >= 0 {
		return s[:i]
	}
	return s
}
