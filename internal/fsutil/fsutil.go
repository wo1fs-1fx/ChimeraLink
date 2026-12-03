// Package fsutil contains cross-platform filesystem helpers: making untrusted file
// names safe on Windows/macOS/Linux, resolving unique names, mirroring a manifest tree
// under a root, walking local sources into a manifest, and free-space queries.
//
// Exported API is frozen (see docs/SPEC.md).
package fsutil

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"chimeralink/internal/protocol"
)

const (
	// maxExtBytes is the longest extension (including the dot) that truncation keeps.
	maxExtBytes = 16
	// maxUniqueAttempts bounds the " (n)" search of UniqueName.
	maxUniqueAttempts = 10000
)

// SanitizeComponent turns one untrusted path component into a name that is valid on
// Windows, macOS and Linux:
//   - Unicode NFC normalisation (golang.org/x/text/unicode/norm)
//   - '/', '\\', ':', '*', '?', '"', '<', '>', '|' and control characters
//     (U+0000–U+001F, U+007F) become '_'
//   - leading/trailing whitespace trimmed; trailing dots and spaces trimmed (Windows)
//   - "", "." and ".." become "_"
//   - Windows reserved device names (CON, PRN, AUX, NUL, COM0–COM9, LPT0–LPT9 and the
//     superscript-digit variants COM¹²³/LPT¹²³), case-insensitive, with or without an
//     extension (e.g. "con.txt"), get a leading '_'
//   - truncated to protocol.MaxNameBytes bytes of UTF-8 without splitting a rune,
//     keeping the extension (up to 16 bytes) when possible
//
// The result is never empty and never contains a path separator.
//
// In addition, invalid UTF-8 bytes and the Unicode bidirectional embedding, override
// and isolate controls (U+202A–U+202E, U+2066–U+2069, used to disguise extensions such
// as "invoice\u202etxt.exe") become '_', and CONIN$/CONOUT$ count as reserved names.
func SanitizeComponent(name string) string {
	s := strings.ToValidUTF8(name, "_")
	s = norm.NFC.String(s)
	s = strings.Map(safeRune, s)
	s = trimName(s)
	s = trimName(truncateName(s, protocol.MaxNameBytes))
	if s == "" || s == "." || s == ".." {
		return "_"
	}
	if isReservedWindowsName(s) {
		s = "_" + s
		if len(s) > protocol.MaxNameBytes {
			// Still starts with '_', so it can neither become empty nor reserved.
			s = trimName(truncateName(s, protocol.MaxNameBytes))
		}
	}
	return s
}

// safeRune maps characters that are invalid or dangerous in file names to '_'.
func safeRune(r rune) rune {
	switch {
	case r < 0x20 || r == 0x7f:
		return '_'
	case r == '/', r == '\\', r == ':', r == '*', r == '?', r == '"', r == '<', r == '>', r == '|':
		return '_'
	case r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
		return '_'
	}
	return r
}

// trimName removes leading/trailing whitespace and trailing dots and spaces until
// the name is stable (Windows silently strips trailing dots and spaces).
func trimName(s string) string {
	for {
		t := strings.TrimRight(strings.TrimSpace(s), ". ")
		if t == s {
			return t
		}
		s = t
	}
}

// truncateName shortens s to at most max bytes without splitting a rune, keeping a
// short extension (≤ maxExtBytes including the dot) when there is one.
func truncateName(s string, max int) string {
	if len(s) <= max {
		return s
	}
	ext := ""
	if i := strings.LastIndexByte(s, '.'); i > 0 && len(s)-i <= maxExtBytes {
		s, ext = s[:i], s[i:]
	}
	return truncateUTF8(s, max-len(ext)) + ext
}

// truncateUTF8 returns the longest prefix of s that is at most n bytes and does not
// end in the middle of a rune.
func truncateUTF8(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// isReservedWindowsName reports whether Windows would treat name as a device name.
// Like Windows, it looks at the part before the first dot with trailing spaces
// removed, so "con.txt" and "NUL .tar.gz" are reserved too.
func isReservedWindowsName(name string) bool {
	base := name
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	base = strings.TrimRight(base, " ")
	if len(base) < 3 || len(base) > 7 {
		return false
	}
	upper := asciiUpper(base)
	switch upper {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	if strings.HasPrefix(upper, "COM") || strings.HasPrefix(upper, "LPT") {
		switch rest := upper[3:]; rest {
		case "0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "¹", "²", "³":
			return true
		}
	}
	return false
}

func asciiUpper(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - ('a' - 'A')
		}
	}
	return string(b)
}

// ValidateRelPath checks a manifest path from the network BEFORE sanitising:
// non-empty, ≤ protocol.MaxPathBytes bytes, valid UTF-8, slash-separated, not absolute
// (no leading '/', no "C:" drive prefix, no leading "\\\\"), no backslashes, no NUL,
// no empty, "." or ".." components, ≤ protocol.MaxPathDepth components.
func ValidateRelPath(p string) error {
	if why := relPathProblem(p); why != "" {
		return fmt.Errorf("fsutil: invalid path %.64q: %s", p, why)
	}
	return nil
}

func relPathProblem(p string) string {
	switch {
	case p == "":
		return "empty"
	case len(p) > protocol.MaxPathBytes:
		return "longer than " + strconv.Itoa(protocol.MaxPathBytes) + " bytes"
	case !utf8.ValidString(p):
		return "not valid UTF-8"
	case strings.IndexByte(p, 0) >= 0:
		return "contains NUL"
	case strings.IndexByte(p, '\\') >= 0:
		return "contains a backslash"
	case p[0] == '/':
		return "absolute"
	case hasDrivePrefix(p):
		return "has a drive prefix"
	}
	depth := 0
	for comp := range strings.SplitSeq(p, "/") {
		depth++
		if depth > protocol.MaxPathDepth {
			return "more than " + strconv.Itoa(protocol.MaxPathDepth) + " components"
		}
		switch comp {
		case "":
			return "empty component"
		case ".", "..":
			return "dot component"
		}
	}
	return ""
}

func hasDrivePrefix(p string) bool {
	if len(p) < 2 || p[1] != ':' {
		return false
	}
	c := p[0]
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// IsJunk reports whether a file name should never be sent:
// ".DS_Store", "._*" (AppleDouble), "Thumbs.db", "desktop.ini" (case-insensitive),
// ".localized".
func IsJunk(name string) bool {
	if strings.HasPrefix(name, "._") {
		return true
	}
	for _, j := range [...]string{".DS_Store", "Thumbs.db", "desktop.ini", ".localized"} {
		if strings.EqualFold(name, j) {
			return true
		}
	}
	return false
}

// UniqueName returns name if neither dir/name exists (os.Lstat, so case-insensitive
// filesystems are respected) nor taken(name) reports true; otherwise the first free
// "base (1).ext", "base (2).ext", … ("name (1)" for directories, i.e. no extension
// split, except for macOS packages such as "Hello.app", which become "Hello (1).app"
// so that they stay apps and documents). For files the extension is the part after the
// last dot unless the dot is the first character (".bashrc" has no extension); a
// ".tar.gz"-style double extension is kept together for .tar.{gz,bz2,xz,zst}. taken may
// be nil. Gives up with an error after 10000 attempts.
//
// Numbered candidates are shortened (without splitting a rune) so that they stay
// within protocol.MaxNameBytes.
func UniqueName(dir, name string, isDir bool, taken func(name string) bool) (string, error) {
	if name == "" {
		return "", errors.New("fsutil: empty name")
	}
	free := func(n string) (bool, error) {
		if taken != nil && taken(n) {
			return false, nil
		}
		_, err := os.Lstat(filepath.Join(dir, n))
		switch {
		case err == nil:
			return false, nil
		case errors.Is(err, fs.ErrNotExist):
			return true, nil
		default:
			return false, err
		}
	}
	for i := 0; i <= maxUniqueAttempts; i++ {
		cand := numberedName(name, isDir, i)
		ok, err := free(cand)
		if err != nil {
			return "", fmt.Errorf("fsutil: check %s: %w", cand, err)
		}
		if ok {
			return cand, nil
		}
	}
	return "", fmt.Errorf("fsutil: no free name for %q in %s after %d attempts", name, dir, maxUniqueAttempts)
}

// numberedName returns name for n == 0 and "base (n).ext" otherwise, never longer
// than protocol.MaxNameBytes bytes.
func numberedName(name string, isDir bool, n int) string {
	if n == 0 {
		return name
	}
	base, ext := name, ""
	if !isDir {
		base, ext = splitExt(name)
	} else if b, e := splitExt(name); e != "" && packageExts[strings.ToLower(e)] {
		base, ext = b, e
	}
	suffix := " (" + strconv.Itoa(n) + ")"
	room := protocol.MaxNameBytes - len(suffix) - len(ext)
	if room < 1 {
		// An extension this long cannot be kept; number the whole name instead.
		base, ext = name, ""
		room = protocol.MaxNameBytes - len(suffix)
	}
	return truncateUTF8(base, room) + suffix + ext
}

// packageExts are folder extensions that macOS treats as a single item (apps, bundles
// and package documents). A numbered copy keeps the extension last ("Hello (1).app"):
// "Hello.app (1)" would be shown and opened as a plain folder.
var packageExts = map[string]bool{
	".app": true, ".appex": true, ".bundle": true, ".framework": true, ".plugin": true,
	".kext": true, ".xpc": true, ".prefpane": true, ".qlgenerator": true, ".mdimporter": true,
	".saver": true, ".component": true, ".vst": true, ".vst3": true, ".wdgt": true,
	".action": true, ".workflow": true, ".scptd": true, ".pkg": true, ".mpkg": true,
	".rtfd": true, ".pages": true, ".numbers": true, ".key": true, ".band": true,
	".logicx": true, ".fcpbundle": true, ".imovielibrary": true, ".photoslibrary": true,
	".musiclibrary": true, ".tvlibrary": true, ".xcodeproj": true, ".xcworkspace": true,
	".xcarchive": true, ".playground": true, ".playgroundbook": true, ".swiftpm": true,
	".docset": true, ".dsym": true, ".mlmodelc": true, ".sparsebundle": true,
}

// splitExt splits a file name into base and extension (see UniqueName).
func splitExt(name string) (base, ext string) {
	for _, de := range [...]string{".tar.gz", ".tar.bz2", ".tar.xz", ".tar.zst"} {
		if len(name) > len(de) && strings.EqualFold(name[len(name)-len(de):], de) {
			return name[:len(name)-len(de)], name[len(name)-len(de):]
		}
	}
	i := strings.LastIndexByte(name, '.')
	if i <= 0 {
		return name, ""
	}
	return name[:i], name[i:]
}
