package discovery

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"time"

	"chimeralink/internal/protocol"
)

// receiveLoop reads datagrams until the socket is closed. Read errors are never
// fatal; persistent errors without data back off so they cannot spin the CPU.
func (s *Service) receiveLoop() {
	buf := make([]byte, protocol.MaxAnnounceBytes+1) // one extra byte detects oversize
	var backoff time.Duration
	for {
		n, src, err := s.conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) || s.ctx.Err() != nil {
				return
			}
			if n > 0 {
				// Windows reports truncated (oversize) datagrams as an error with data.
				s.invalid.Add(1)
				continue
			}
			s.logEvery("read", time.Minute, "discovery: receive error: %v", err)
			backoff = min(max(2*backoff, 5*time.Millisecond), 500*time.Millisecond)
			if !sleepCtx(s.ctx, backoff) {
				return
			}
			continue
		}
		backoff = 0
		s.handleDatagram(buf[:n], src, time.Now())
	}
}

// handleDatagram validates one datagram, checks its signature and applies it to
// the peer table (see protocol.Announcement for the rules). Invalid datagrams
// (malformed, unsigned, forged, relayed from an address that is not the
// sender's own, replies meant for another device) and datagrams that cannot
// change anything (not newer than what was accepted from the device, byes of
// devices that are not in the table, devices the table doesn't remember beyond
// their source's allowance of new devices) change nothing.
func (s *Service) handleDatagram(b []byte, src netip.AddrPort, now time.Time) {
	if len(b) > protocol.MaxAnnounceBytes {
		s.invalid.Add(1)
		return
	}
	ip := src.Addr().Unmap()
	if !validSourceIP(ip) || (ip.IsLoopback() && !s.loopbackOK) {
		s.invalid.Add(1)
		return
	}
	src = netip.AddrPortFrom(ip, src.Port())
	d, err := decodeAnnouncement(b)
	if err != nil {
		s.invalid.Add(1)
		switch {
		case d.dev.ID == "" || d.dev.ID == s.selfID():
		case errors.Is(err, errUnsigned):
			// Most likely a device with a ChimeraLink from before signed discovery.
			s.logEvery("unsigned", 10*time.Minute, "discovery: ignoring unsigned announcements from %s (%q): that device needs a newer ChimeraLink", ip, d.dev.Name)
		case errors.Is(err, errOldFormat):
			s.logEvery("old format", 10*time.Minute, "discovery: ignoring announcements in an older format from %s (%q): that device needs a newer ChimeraLink", ip, d.dev.Name)
		}
		return
	}
	if d.dev.ID == s.selfID() {
		s.ownDropped.Add(1) // our own multicast/broadcast looping back
		return
	}
	// A datagram counts only from an address its sender signed as its own: one
	// relayed by another host (or rewritten by NAT) is not evidence of where the
	// device can be reached.
	if !slices.Contains(d.addrs, ip.String()) {
		s.invalid.Add(1)
		s.logEvery("foreign source", 10*time.Minute, "discovery: ignoring announcements for %q from %s: that address isn't one the device announces as its own (relayed, or a NAT in between)", d.dev.Name, ip)
		return
	}
	// A reply answers one device's datagram; only that device may use it.
	if d.typ == protocol.AnnounceReply && d.to != s.selfID() {
		s.invalid.Add(1)
		return
	}
	// A datagram that could not change anything is dropped before the (costly)
	// signature check.
	if apply, limited := s.mayApply(&d, ip, now); !apply {
		s.ignored.Add(1)
		if limited {
			s.logAdmission(refusedNewIDs, ip)
		}
		return
	}
	if !s.keys.verify(&d) {
		s.invalid.Add(1)
		return
	}
	s.received.Add(1)
	switch d.typ {
	case protocol.AnnounceBye:
		s.handleBye(d.dev.ID, d.ts, now)
	case protocol.AnnounceHello:
		newest, wasFresh := s.observeUDP(d.dev, d.ts, src, now)
		if newest && (d.query || !wasFresh) {
			s.reply(d.dev.ID, src, now)
		}
	case protocol.AnnounceReply:
		s.observeUDP(d.dev, d.ts, src, now)
	}
}

// validSourceIP rejects source addresses no real device can have.
func validSourceIP(ip netip.Addr) bool {
	return ip.Is4() && !ip.IsUnspecified() && !ip.IsMulticast() && ip != limitedBroadcast
}

var (
	// errUnsigned marks a well-formed datagram without ts, key or sig (the format
	// of ChimeraLink builds before signed discovery).
	errUnsigned = errors.New("unsigned announcement")
	// errOldFormat marks a signed datagram without addrs (the format of ChimeraLink
	// builds before discovery v2, whose signatures cover other bytes).
	errOldFormat = errors.New("announcement in an older format")
)

// decodeAnnouncement parses and validates a datagram. The JSON must be exactly one
// object with fields of the right types (unknown fields are ignored for forward
// compatibility); magic, proto and type must match, ts must be positive, the
// device info is sanitised, addrs must hold 1 to maxOwnAddrs IPv4 addresses in
// canonical dotted form, to must be a device ID in a reply and empty otherwise,
// key must be the base64 SubjectPublicKeyInfo whose fingerprint is the device ID
// and sig must be present. The signature itself is checked by keyCache.verify.
// With errUnsigned or errOldFormat the returned datagram carries the (sanitised,
// unauthenticated) device info, for logging only.
func decodeAnnouncement(b []byte) (datagram, error) {
	var w wireAnnouncement
	if err := json.Unmarshal(b, &w); err != nil {
		return datagram{}, fmt.Errorf("malformed announcement: %w", err)
	}
	if w.Magic != protocol.AnnounceMagic {
		return datagram{}, errors.New("wrong magic")
	}
	if w.Proto != protocol.Version {
		return datagram{}, fmt.Errorf("unsupported protocol %d", w.Proto)
	}
	switch w.Type {
	case protocol.AnnounceHello, protocol.AnnounceReply, protocol.AnnounceBye:
	default:
		return datagram{}, fmt.Errorf("unknown announcement type %q", w.Type)
	}
	var raw protocol.DeviceInfo
	if err := json.Unmarshal(w.Device, &raw); err != nil {
		return datagram{}, fmt.Errorf("malformed device info: %w", err)
	}
	dev, err := sanitizeDevice(raw)
	if err != nil {
		return datagram{}, err
	}
	if w.TS <= 0 || w.Key == "" || w.Sig == "" {
		return datagram{dev: dev}, errUnsigned
	}
	if len(w.Addrs) == 0 {
		return datagram{dev: dev}, errOldFormat
	}
	if len(w.Addrs) > maxOwnAddrs {
		return datagram{}, fmt.Errorf("%d addresses (limit %d)", len(w.Addrs), maxOwnAddrs)
	}
	for _, a := range w.Addrs {
		if !canonicalIPv4(a) {
			return datagram{}, fmt.Errorf("invalid address %q", a)
		}
	}
	switch {
	case w.Type == protocol.AnnounceReply && !protocol.ValidDeviceID(w.To):
		return datagram{}, errors.New("reply without a valid recipient")
	case w.Type != protocol.AnnounceReply && w.To != "":
		return datagram{}, fmt.Errorf("%s with a recipient", w.Type)
	}
	key, err := base64.StdEncoding.DecodeString(w.Key)
	if err != nil {
		return datagram{}, fmt.Errorf("malformed key: %w", err)
	}
	if fingerprint(key) != dev.ID {
		return datagram{}, errors.New("the key does not belong to the device ID")
	}
	sig, err := base64.StdEncoding.DecodeString(w.Sig)
	if err != nil {
		return datagram{}, fmt.Errorf("malformed signature: %w", err)
	}
	return datagram{typ: w.Type, query: w.Query, ts: w.TS, to: w.To, addrs: w.Addrs, dev: dev, raw: w.Device, key: key, sig: sig}, nil
}

// canonicalIPv4 reports whether s is an IPv4 address in canonical dotted-decimal
// form ("203.0.113.10": no leading zeros, no IPv6 notation, no port).
func canonicalIPv4(s string) bool {
	a, err := netip.ParseAddr(s)
	return err == nil && a.Is4() && a.String() == s
}

// reply answers a datagram of device id with a unicast reply to its source,
// addressed to id ("to"), at most once per second per device and within a global
// budget (a spoofed flood must not turn us into an amplifier). Before Start there
// is no socket to answer from and nothing is sent.
func (s *Service) reply(id string, dst netip.AddrPort, now time.Time) {
	if dst.Port() == 0 {
		return
	}
	s.mu.Lock()
	if s.conn == nil || s.closed {
		s.mu.Unlock()
		return
	}
	if last, ok := s.replies[id]; ok && now.Sub(last) < replyMinGap {
		s.mu.Unlock()
		return
	}
	if !s.replyBudget.take(now) {
		s.mu.Unlock()
		return
	}
	s.replies[id] = now
	s.mu.Unlock()
	if b, ok := s.payload(protocol.AnnounceReply, false, id); ok {
		s.send(b, dest{addr: dst, kind: destUnicast})
	}
}

// mayApply reports whether a datagram from src could change the peer table given
// what was accepted from its device: announcements and replies must be newer
// (or a prompt copy of the newest), and a device that the table doesn't
// remember (neither in the table nor left it within tsMemoryFor) and that is not
// kept must be within its source's allowance of new devices (limited reports
// that it is not; see chargedLocked); byes must concern a device in the table
// and be at least as new as its newest datagram.
func (s *Service) mayApply(d *datagram, src netip.Addr, now time.Time) (apply, limited bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d.typ == protocol.AnnounceBye {
		return s.byeAppliesLocked(d.dev.ID, d.ts, now), false
	}
	switch s.udpOrderLocked(d.dev.ID, d.ts, now) {
	case udpIgnored:
		return false, false
	case udpCopy:
		return true, false
	}
	if !s.mayIntroduceLocked(d.dev.ID, src, now) {
		return false, true
	}
	return true, false
}

// handleBye applies a verified bye: if the device is in the table and the bye is
// at least as new as its newest accepted datagram, the device is removed at once
// and the bye's timestamp is remembered for tsMemoryFor, so a replayed older
// datagram cannot bring it back. Byes of devices that are not in the table leave
// no mark (so they cannot push out the marks of real devices).
func (s *Service) handleBye(id string, ts int64, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || !s.byeAppliesLocked(id, ts, now) {
		return
	}
	s.removePeerLocked(id, ts, now)
}
