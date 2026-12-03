package main

import (
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

	"chimeralink/internal/app"
	"chimeralink/internal/config"
)

// minIDPrefix is the shortest device ID prefix accepted as a target.
const minIDPrefix = 4

// errAmbiguous is wrapped by the resolvers when several devices match.
var errAmbiguous = errors.New("more than one device matches")

// matchKind says how a device was found.
type matchKind int

const (
	matchName matchKind = iota // its exact name or a unique prefix of it
	matchID                    // its device ID or short ID (prefix)
)

// idPrefix reads target as the beginning of a device ID: hex digits, at least 4
// of them, with an optional single dash after the first 4 ("4F2A-9C1B", "4f2a9c", a
// full ID). It returns the digits in lower case, without the dash.
func idPrefix(target string) (string, bool) {
	t := strings.TrimSpace(target)
	if len(t) > 4 && t[4] == '-' {
		t = t[:4] + t[5:]
	}
	if len(t) < minIDPrefix || len(t) > 64 {
		return "", false
	}
	for i := 0; i < len(t); i++ {
		if c := t[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return "", false
		}
	}
	return strings.ToLower(t), true
}

// matchTarget finds the device a target means among peers, without regard to trusted
// devices. A target that looks like an ID (idPrefix) is read as an ID first: when any
// device's ID starts with it, only those devices count, whatever the others are called
// (a device can give itself any name, another device's ID included, but not its ID).
// Then come the exact name (ignoring case) and a unique name prefix.
func matchTarget(peers []app.PeerView, target string) (app.PeerView, matchKind, error) {
	t := strings.TrimSpace(target)
	if t == "" {
		return app.PeerView{}, matchName, errors.New("no device given")
	}
	if m := filterByIDPrefix(peers, t); len(m) > 0 {
		p, err := pickOne(m, t)
		return p, matchID, err
	}
	lower := strings.ToLower(t)
	if m := filterPeers(peers, func(p app.PeerView) bool { return strings.ToLower(p.Name) == lower }); len(m) > 0 {
		p, err := pickOne(m, t)
		return p, matchName, err
	}
	if m := filterPeers(peers, func(p app.PeerView) bool { return strings.HasPrefix(strings.ToLower(p.Name), lower) }); len(m) > 0 {
		p, err := pickOne(m, t)
		return p, matchName, err
	}
	return app.PeerView{}, matchName, notFound(peers, t)
}

// resolveDevice finds the device a command means among cands: the online devices for
// "send --to" and "trust", plus the offline trusted devices for "untrust"
// (withTrustedDevices).
//
// Devices announce their names themselves, without any proof, so any device on the
// network can copy another one's name, or call itself after another one's ID.
// A target that designates trusted devices (reservedFor) therefore only ever resolves
// to one of those: when none of them is among cands the result is a
// *trustedOfflineError, even if other devices match the target. Every other target
// resolves with matchTarget.
func resolveDevice(cands []app.PeerView, trusted []config.TrustedDevice, target string) (app.PeerView, matchKind, error) {
	t := strings.TrimSpace(target)
	if t == "" {
		return app.PeerView{}, matchName, errors.New("no device given")
	}
	trusted = withTrustedPeers(trusted, cands)
	reserved, kind := reservedFor(cands, trusted, t)
	if len(reserved) == 0 {
		return matchTarget(cands, t)
	}
	isReserved := func(p app.PeerView) bool { return trustedHas(reserved, p.ID) }
	if in := filterPeers(cands, isReserved); len(in) > 0 {
		p, err := pickOne(in, t)
		return p, kind, err
	}
	prefix, idLike := idPrefix(t)
	e := &trustedOfflineError{trusted: reserved}
	for _, p := range cands {
		if !isReserved(p) && (sameName(p.Name, t) || (idLike && strings.HasPrefix(strings.ToLower(p.ID), prefix))) {
			e.others = append(e.others, lookalike{peer: p, id: chooseID(p, cands, trusted)})
		}
	}
	return app.PeerView{}, kind, e
}

// resolveTarget resolves the target of "chimeralink trust" and "untrust" (resolveDevice).
func resolveTarget(cands []app.PeerView, trusted []config.TrustedDevice, target string) (app.PeerView, error) {
	p, _, err := resolveDevice(cands, trusted, target)
	return p, err
}

// resolveSendTarget resolves the target of "send --to" among the online peers
// (resolveDevice). warn reports that an untrusted device was picked by its name, so
// the user should compare the verification codes.
func resolveSendTarget(peers []app.PeerView, trusted []config.TrustedDevice, target string) (p app.PeerView, warn bool, err error) {
	p, kind, err := resolveDevice(peers, trusted, target)
	if err != nil {
		return app.PeerView{}, false, err
	}
	return p, kind == matchName && !p.Trusted && !trustedHas(trusted, p.ID), nil
}

// reservedFor returns the trusted devices that the target t designates, and how. A
// target that looks like an ID designates the trusted devices whose ID
// starts with it. Otherwise, or when no trusted ID starts with it, it designates the
// trusted devices called t: by the name stored when they were trusted (settings
// trusted_devices; the core updates it when a trusted device renames itself) or by
// the name a trusted device among cands uses now. Names are compared like sameName.
func reservedFor(cands []app.PeerView, trusted []config.TrustedDevice, t string) ([]config.TrustedDevice, matchKind) {
	if prefix, ok := idPrefix(t); ok {
		var m []config.TrustedDevice
		for _, d := range trusted {
			if strings.HasPrefix(strings.ToLower(d.ID), prefix) {
				m = append(m, d)
			}
		}
		if len(m) > 0 {
			return m, matchID
		}
	}
	var m []config.TrustedDevice
	for _, d := range trusted {
		if sameName(d.Name, t) || slices.ContainsFunc(cands, func(p app.PeerView) bool { return sameID(p.ID, d.ID) && sameName(p.Name, t) }) {
			m = append(m, d)
		}
	}
	return m, matchName
}

// withTrustedPeers adds the devices among cands that the core marks as trusted but
// that are missing from trusted (normally none: both come from the same state).
func withTrustedPeers(trusted []config.TrustedDevice, cands []app.PeerView) []config.TrustedDevice {
	out := trusted
	for _, p := range cands {
		if p.Trusted && !trustedHas(trusted, p.ID) {
			if len(out) == len(trusted) {
				out = slices.Clone(trusted)
			}
			out = append(out, config.TrustedDevice{ID: p.ID, Name: p.Name, Platform: p.Platform})
		}
	}
	return out
}

// trustedHas reports whether id is one of the trusted devices.
func trustedHas(trusted []config.TrustedDevice, id string) bool {
	return slices.ContainsFunc(trusted, func(d config.TrustedDevice) bool { return sameID(d.ID, id) })
}

// sameID compares device IDs (hex, any case).
func sameID(a, b string) bool { return strings.EqualFold(a, b) }

// sameName reports whether two device names are the same for a person typing them:
// case, surrounding space and runs of spaces don't matter.
func sameName(a, b string) bool {
	return strings.EqualFold(strings.Join(strings.Fields(a), " "), strings.Join(strings.Fields(b), " "))
}

// chooseID is what to type to pick the untrusted device p although the target was
// taken: its short ID, or its full ID when the short one designates a trusted device
// too (p made its ID begin like a trusted one's) or doesn't pick p alone.
func chooseID(p app.PeerView, cands []app.PeerView, trusted []config.TrustedDevice) string {
	short := peerShortID(p)
	if reserved, _ := reservedFor(cands, trusted, short); len(reserved) == 0 {
		if q, _, err := matchTarget(cands, short); err == nil && sameID(q.ID, p.ID) {
			return short
		}
	}
	return p.ID
}

// trustedOfflineError: the target designates trusted devices, and none of them is
// online.
type trustedOfflineError struct {
	trusted []config.TrustedDevice // the trusted devices the target designates
	others  []lookalike            // online devices the target matches too, which aren't trusted under it
	trust   bool                   // for "chimeralink trust" (else "send --to"): how to pick another device anyway
}

// lookalike is an online device that matches a reserved target.
type lookalike struct {
	peer app.PeerView
	id   string // what to type to pick it anyway (chooseID)
}

func (e *trustedOfflineError) Error() string {
	var b strings.Builder
	switch {
	case len(e.trusted) == 1:
		d := e.trusted[0]
		fmt.Fprintf(&b, "Your trusted device %q (%s) isn't online.", app.SafeText(d.Name, 64), shortID(d.ID))
	case allNamed(e.trusted, func(d config.TrustedDevice) string { return d.Name }):
		ids := make([]string, 0, len(e.trusted))
		for _, d := range e.trusted {
			ids = append(ids, shortID(d.ID))
		}
		fmt.Fprintf(&b, "Your trusted devices called %q (%s) aren't online.", app.SafeText(e.trusted[0].Name, 64), strings.Join(ids, ", "))
	default:
		list := make([]string, 0, len(e.trusted))
		for _, d := range e.trusted {
			list = append(list, fmt.Sprintf("%q (%s)", app.SafeText(d.Name, 64), shortID(d.ID)))
		}
		fmt.Fprintf(&b, "Your trusted devices %s aren't online.", strings.Join(list, ", "))
	}
	switch len(e.others) {
	case 0:
	case 1:
		o := e.others[0]
		fmt.Fprintf(&b, " Another device called %q is online (%s), but it isn't the trusted one.", app.SafeText(o.peer.Name, 64), peerShortID(o.peer))
		if e.trust {
			fmt.Fprintf(&b, " To trust it anyway, run: chimeralink trust %s", o.id)
		} else {
			fmt.Fprintf(&b, " To send to it anyway, use --to %s.", o.id)
		}
	default:
		ids := make([]string, 0, len(e.others))
		named := make([]string, 0, len(e.others))
		for _, o := range e.others {
			ids = append(ids, o.id)
			named = append(named, fmt.Sprintf("%q (%s)", app.SafeText(o.peer.Name, 64), o.id))
		}
		if allNamed(e.others, func(o lookalike) string { return o.peer.Name }) {
			fmt.Fprintf(&b, " Other devices called %q are online (%s), but none of them is the trusted one.", app.SafeText(e.others[0].peer.Name, 64), strings.Join(ids, ", "))
		} else {
			fmt.Fprintf(&b, " Other devices that match are online (%s), but none of them is the trusted one.", strings.Join(named, ", "))
		}
		if e.trust {
			b.WriteString(" To trust one of them anyway, run chimeralink trust with its ID.")
		} else {
			b.WriteString(" To send to one of them anyway, use --to with its ID.")
		}
	}
	return b.String()
}

// trusts reports whether id is one of the trusted devices the target designates.
func (e *trustedOfflineError) trusts(id string) bool { return trustedHas(e.trusted, id) }

// allNamed reports whether every element of list has the same name (sameName).
func allNamed[T any](list []T, name func(T) string) bool {
	for _, x := range list {
		if !sameName(name(x), name(list[0])) {
			return false
		}
	}
	return true
}

// peerShortID is the "XXXX-XXXX" form of an online device's ID.
func peerShortID(p app.PeerView) string {
	if p.ShortID != "" {
		return p.ShortID
	}
	return shortID(p.ID)
}

func filterPeers(peers []app.PeerView, keep func(app.PeerView) bool) []app.PeerView {
	var out []app.PeerView
	for _, p := range peers {
		if keep(p) {
			out = append(out, p)
		}
	}
	return out
}

// filterByIDPrefix returns the devices whose ID starts with t, when t looks like an
// ID (idPrefix).
func filterByIDPrefix(peers []app.PeerView, t string) []app.PeerView {
	prefix, ok := idPrefix(t)
	if !ok {
		return nil
	}
	return filterPeers(peers, func(p app.PeerView) bool { return strings.HasPrefix(strings.ToLower(p.ID), prefix) })
}

// pickOne returns the only match or an ambiguity error listing the candidates (by
// full ID where short IDs don't tell them apart).
func pickOne(m []app.PeerView, t string) (app.PeerView, error) {
	if len(m) == 1 {
		return m[0], nil
	}
	names := make([]string, 0, len(m))
	for _, p := range m {
		id := peerShortID(p)
		if slices.ContainsFunc(m, func(o app.PeerView) bool { return !sameID(o.ID, p.ID) && peerShortID(o) == id }) {
			id = p.ID
		}
		names = append(names, fmt.Sprintf("%s (%s)", app.SafeText(p.Name, 64), id))
	}
	return app.PeerView{}, fmt.Errorf("%w %q: %s. Use the device ID to choose one", errAmbiguous, t, strings.Join(names, ", "))
}

// notFound explains that no device matched and lists the nearby ones.
func notFound(peers []app.PeerView, t string) error {
	if len(peers) == 0 {
		return fmt.Errorf("no device named %q was found: no ChimeraLink devices are visible. Make sure ChimeraLink is open on the other computer and both are on the same network, or use its IP address", t)
	}
	names := make([]string, 0, len(peers))
	for _, p := range peers {
		names = append(names, app.SafeText(p.Name, 64))
	}
	slices.Sort(names)
	return fmt.Errorf("no device named %q. Nearby: %s", t, strings.Join(names, ", "))
}

// isAddressTarget reports whether t is an IP address, ip:port or host:port.
func isAddressTarget(t string) bool {
	if host, port, err := net.SplitHostPort(t); err == nil {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return false
		}
		return net.ParseIP(host) != nil || looksLikeHostname(host)
	}
	return net.ParseIP(t) != nil
}

// looksLikeHostname reports whether t could be a DNS name ("nas.local", "localhost").
func looksLikeHostname(t string) bool {
	if t == "" || len(t) > 253 || (!strings.Contains(t, ".") && !strings.EqualFold(t, "localhost")) {
		return false
	}
	for _, r := range t {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_') {
			return false
		}
	}
	return !strings.HasPrefix(t, ".") && !strings.HasPrefix(t, "-")
}
