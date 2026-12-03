package discovery

import (
	"errors"
	"fmt"
	"strings"
	"unicode"

	"chimeralink/internal/protocol"
)

// maxVersionRunes bounds the displayed app version of a peer.
const maxVersionRunes = 32

// sanitizeDevice validates device info received from the network (or returned by a
// probe) and returns a cleaned copy: the ID must be a device ID, Protocol must be
// protocol.Version and Port 1..65535; the name is made displayable (see
// sanitizeText) and must not end up empty, and a name that looks like a device ID
// (LooksLikeDeviceID) is shown as "Device <name>" so it can't pass for one;
// unknown platforms become "other", unknown receive modes "everyone", unknown
// kinds "unknown". It is idempotent.
func sanitizeDevice(d protocol.DeviceInfo) (protocol.DeviceInfo, error) {
	if !protocol.ValidDeviceID(d.ID) {
		return protocol.DeviceInfo{}, errors.New("invalid device id")
	}
	if d.Protocol != protocol.Version {
		return protocol.DeviceInfo{}, fmt.Errorf("unsupported device protocol %d", d.Protocol)
	}
	if d.Port < 1 || d.Port > 65535 {
		return protocol.DeviceInfo{}, fmt.Errorf("invalid device port %d", d.Port)
	}
	name := sanitizeName(d.Name)
	if name == "" {
		return protocol.DeviceInfo{}, errors.New("empty device name")
	}
	if LooksLikeDeviceID(name) {
		name = sanitizeName(idLikeNamePrefix + name)
	}
	return protocol.DeviceInfo{
		ID:       d.ID,
		Name:     name,
		Platform: sanitizePlatform(d.Platform),
		Kind:     sanitizeKind(d.Kind),
		Version:  sanitizeText(d.Version, maxVersionRunes),
		Protocol: protocol.Version,
		Port:     d.Port,
		Receive:  sanitizeReceive(d.Receive),
	}, nil
}

// idLikeNamePrefix is put in front of announced names that look like device IDs.
const idLikeNamePrefix = "Device "

// LooksLikeDeviceID reports whether a device name, after trimming white space,
// looks like a device ID or its short form ("6178-89A9", "617889a9", a full ID):
// it matches ^[0-9A-Fa-f]{4}-?[0-9A-Fa-f]{4,64}$. Discovery shows such announced
// names as "Device <name>" (docs/SPEC.md §2.2), so a device can't pass itself off
// as another device's ID; the app refuses them as this device's own name.
func LooksLikeDeviceID(name string) bool {
	s := strings.TrimSpace(name)
	if len(s) < 8 || !isHex(s[:4]) {
		return false
	}
	rest := strings.TrimPrefix(s[4:], "-")
	return len(rest) >= 4 && len(rest) <= 64 && isHex(rest)
}

// isHex reports whether s consists of ASCII hex digits only.
func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}

// sanitizeName cleans a device name to at most protocol.MaxDeviceNameRunes runes.
func sanitizeName(s string) string { return sanitizeText(s, protocol.MaxDeviceNameRunes) }

// sanitizeText makes untrusted text safe to show on one line: invalid UTF-8 becomes
// U+FFFD, every run of white space (including tabs and line breaks) becomes one
// space, control characters and invisible format characters (bidi overrides,
// zero-width spaces, BOM) are removed, the result is trimmed and cut to maxRunes
// runes. Joiners and tag characters used by emoji sequences are kept.
func sanitizeText(s string, maxRunes int) string {
	out := make([]rune, 0, min(len(s), maxRunes))
	space := false
	for _, r := range s { // ranging over a string yields U+FFFD for invalid bytes
		switch {
		case unicode.IsSpace(r):
			space = true
			continue
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r) && !keepFormatRune(r):
			continue
		}
		if space && len(out) > 0 {
			if len(out)+1 >= maxRunes {
				break
			}
			out = append(out, ' ')
		}
		space = false
		out = append(out, r)
		if len(out) >= maxRunes {
			break
		}
	}
	return strings.TrimSpace(string(out))
}

// keepFormatRune lists the format (Cf) characters that are needed to render text
// correctly: zero-width (non-)joiners and the emoji tag characters.
func keepFormatRune(r rune) bool {
	return r == '\u200c' || r == '\u200d' || (r >= 0xE0020 && r <= 0xE007F)
}

func sanitizePlatform(p protocol.Platform) protocol.Platform {
	switch p {
	case protocol.PlatformMac, protocol.PlatformWindows, protocol.PlatformLinux, protocol.PlatformOther:
		return p
	}
	return protocol.PlatformOther
}

func sanitizeReceive(m protocol.ReceiveMode) protocol.ReceiveMode {
	if m.Valid() {
		return m
	}
	return protocol.ReceiveEveryone
}

func sanitizeKind(k string) string {
	switch k = strings.ToLower(strings.TrimSpace(k)); k {
	case "", "laptop", "desktop", "server", "unknown":
		return k
	}
	return "unknown"
}
