package transfer

import (
	"errors"
	"io/fs"
	"net"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"chimeralink/internal/identity"
	"chimeralink/internal/protocol"
)

// maxReasonRunes bounds reasons received from peers.
const maxReasonRunes = 160

// Friendly, user-facing messages. Names are display names of devices.
func reasonUnreachable(name string) string {
	return "Couldn't reach " + name + ". Make sure ChimeraLink is open there and both computers are on the same network."
}
func reasonSecurity(name string) string {
	return "Security check failed: " + name + "'s identity has changed."
}
func reasonDeclinedBy(name string) string  { return "Declined by " + name }
func reasonBusy(name string) string        { return name + " is busy - try again in a moment" }
func reasonNoResponse(name string) string  { return "No response from " + name }
func reasonCancelledBy(name string) string { return "Cancelled by " + name }
func reasonNoSpace(name string) string     { return "Not enough disk space on " + name }
func reasonNotReceiving(name string) string {
	return name + " is not receiving files right now"
}
func reasonTrustedOnly(name string) string {
	return name + " only accepts from trusted devices"
}
func reasonRejected(name string) string {
	return name + " couldn't accept this transfer. Make sure ChimeraLink is up to date on both computers."
}
func reasonConnectionLost(name string) string {
	return "Lost the connection to " + name + ". Try sending again."
}
func reasonVerifySetup(name string) string {
	return "Couldn't set up the verification code with " + name + "."
}

const (
	reasonInterrupted    = "Transfer interrupted"
	reasonNoResponseSelf = "No response"
	reasonNeverStarted   = "Sender never started"
	reasonBrowserStopped = "Upload from the app window stopped"
	reasonShutdown       = "Interrupted"
	// A receiver declines an offer whose sender revealed a malformed verification
	// nonce, or none in time, with these reasons; the sender recognises them.
	reasonVerifyFailed  = "The verification failed."
	reasonVerifyTimeout = "The other device didn't finish the verification."
)

// displayName cleans a device name received from the network (or the app) for use
// in messages: no control/format characters, collapsed whitespace, at most
// protocol.MaxDeviceNameRunes runes; an empty name becomes "device XXXX-XXXX".
func displayName(name, id string) string {
	if n := cleanText(name, protocol.MaxDeviceNameRunes); n != "" {
		return n
	}
	if id == "" {
		return "the other device"
	}
	return "device " + identity.ShortID(id)
}

// cleanReason sanitises a reason received from a peer; "" if nothing is left.
func cleanReason(s string) string { return cleanText(s, maxReasonRunes) }

// cleanText removes control and formatting characters (including bidi overrides),
// collapses runs of whitespace into single spaces, trims, and truncates to max runes
// (adding "…" when shortened).
func cleanText(s string, max int) string {
	s = strings.ToValidUTF8(s, "")
	var b strings.Builder
	space := false
	n := 0
	for _, r := range s {
		switch {
		case unicode.IsSpace(r):
			space = b.Len() > 0
			continue
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r):
			continue
		}
		if space {
			b.WriteByte(' ')
			n++
			space = false
		}
		if n >= max {
			return strings.TrimSpace(b.String()) + "…"
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// cleanDeviceInfo returns a copy of a peer's self-description that is safe to show
// and store.
func cleanDeviceInfo(d protocol.DeviceInfo) protocol.DeviceInfo {
	d.Name = displayName(d.Name, d.ID)
	switch d.Platform {
	case protocol.PlatformMac, protocol.PlatformWindows, protocol.PlatformLinux:
	default:
		d.Platform = protocol.PlatformOther
	}
	d.Kind = cleanText(d.Kind, 16)
	d.Version = cleanText(d.Version, 32)
	if d.Port < 0 || d.Port > 65535 {
		d.Port = 0
	}
	if !d.Receive.Valid() {
		d.Receive = ""
	}
	return d
}

func peerRefOf(id string, d protocol.DeviceInfo) PeerRef {
	d = cleanDeviceInfo(d)
	return PeerRef{ID: id, Name: d.Name, Platform: d.Platform, Kind: d.Kind}
}

// hostOf returns the IP part of "ip:port".
func hostOf(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}

// collectReason turns a CollectSources error into a friendly reason.
func collectReason(err error) string {
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		name := quoteName(pe.Path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return name + " was not found"
		case errors.Is(err, fs.ErrPermission):
			return "No permission to read " + name
		default:
			return "Couldn't read " + name
		}
	}
	msg := strings.TrimPrefix(err.Error(), "fsutil: ")
	if msg == "" {
		return "Couldn't read the files to send"
	}
	r, size := utf8.DecodeRuneInString(msg)
	return string(unicode.ToUpper(r)) + msg[size:]
}

// quoteName formats the base name of a local path for messages.
func quoteName(p string) string {
	base := path.Base(strings.ReplaceAll(p, "\\", "/"))
	return "“" + cleanText(base, 80) + "”"
}
