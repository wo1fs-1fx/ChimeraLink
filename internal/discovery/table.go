package discovery

import (
	"net/netip"
	"slices"
	"strings"
	"time"

	"chimeralink/internal/protocol"
)

// addrEntry is one known address of a peer.
type addrEntry struct {
	addr    string    // "ip:port"
	seen    time.Time // last confirmation of any kind
	udpSeen time.Time // last confirmation by a UDP datagram (zero if never)
}

// peerEntry is the table record of a device. A peer is online while its UDP
// freshness (udpSeen within Expiry) or its probe freshness (tcpSeen within
// 2.5 × ProbeInterval) holds.
type peerEntry struct {
	info      protocol.DeviceInfo
	addrs     []addrEntry
	lastSeen  time.Time
	udpTS     int64          // timestamp of the newest accepted announce/reply (0: none)
	udpSeen   time.Time      // when that datagram arrived (copies do not refresh it)
	udpSrc    netip.AddrPort // its source (for unicast byes)
	tcpSeen   time.Time      // last successful probe or authenticated contact
	tcpSource string         // SourceManual, SourceLearned or SourceScan of tcpSeen
}

// udpOrder classifies an announce/reply against the newest datagram accepted from
// its device (protocol.Announcement).
type udpOrder uint8

const (
	udpIgnored udpOrder = iota // older, a late copy, or not newer than a remembered ts: no effect
	udpCopy                    // a prompt copy of the newest datagram: may fill a free address slot
	udpNewest                  // newer than anything accepted: updates info, freshness and address
)

// admission is the outcome of adding a device that is not in the table.
type admission uint8

const (
	admitted       admission = iota
	admittedEvict            // admitted in place of the least recently seen evictable entry
	refusedFull              // the table is full of kept or TLS-confirmed devices
	refusedNewIDs            // the datagram's source IP introduced newIDsPerSource devices within newIDWindow (chargedLocked)
	admissionUnset           // no new device was involved
)

// confirm records that addr just proved to reach the peer, through the device's
// newest datagram (udp) or a TLS confirmation (probe, scan, learn). Addresses are
// kept most recently confirmed first, deduplicated and capped at maxAddrs, with
// two rules so the preferred (first) address does not flap:
//   - an address confirmed within stickyWindow of the first one does not take
//     the first place from it (several paths of one announcement round);
//   - a TCP confirmation does not displace a first address that UDP confirmed
//     within udpExpiry: live announcements are the fresher evidence.
func (p *peerEntry) confirm(addr string, now time.Time, udp bool, udpExpiry time.Duration) {
	i := slices.IndexFunc(p.addrs, func(a addrEntry) bool { return a.addr == addr })
	e := addrEntry{addr: addr}
	if i >= 0 {
		e = p.addrs[i]
	}
	e.seen = now
	if udp {
		e.udpSeen = now
	}
	if i == 0 {
		p.addrs[0] = e
		return
	}
	if i > 0 {
		p.addrs = slices.Delete(p.addrs, i, i+1)
	}
	pos := 0
	if len(p.addrs) > 0 {
		front := p.addrs[0]
		switch {
		case now.Sub(front.seen) < stickyWindow:
			pos = 1
		case !udp && !front.udpSeen.IsZero() && now.Sub(front.udpSeen) <= udpExpiry:
			pos = 1
		}
	}
	p.addrs = slices.Insert(p.addrs, pos, e)
	if len(p.addrs) > maxAddrs {
		p.addrs = p.addrs[:maxAddrs]
	}
}

// fill records a copy of the device's newest datagram (equal ts) that arrived
// from addr: a known address is refreshed where it is, a new one only takes a
// free slot at the end of the list. A copy never moves, evicts or precedes
// another address, so it can never take the first place.
func (p *peerEntry) fill(addr string, now time.Time) bool {
	if i := slices.IndexFunc(p.addrs, func(a addrEntry) bool { return a.addr == addr }); i >= 0 {
		p.addrs[i].seen, p.addrs[i].udpSeen = now, now
		return false
	}
	if len(p.addrs) == 0 || len(p.addrs) >= maxAddrs {
		return false
	}
	p.addrs = append(p.addrs, addrEntry{addr: addr, seen: now, udpSeen: now})
	return true
}

// newestTSLocked returns the newest timestamp accepted from device id: that of
// its newest announce/reply, or the one remembered after its entry left the
// table (within tsMemoryFor), whichever is newer (0 if none).
func (s *Service) newestTSLocked(id string, now time.Time) int64 {
	ts := s.gone.lookup(id, now)
	if p := s.peers[id]; p != nil {
		ts = max(ts, p.udpTS)
	}
	return ts
}

// udpOrderLocked classifies an announce/reply with timestamp ts from device id.
// An equal timestamp is the same datagram arriving over another path; such copies
// arrive within milliseconds of each other, so one arriving later than dupWindow
// after the first is a replay and is ignored.
func (s *Service) udpOrderLocked(id string, ts int64, now time.Time) udpOrder {
	newest := s.newestTSLocked(id, now)
	switch p := s.peers[id]; {
	case ts > newest:
		return udpNewest
	case ts == newest && p != nil && p.udpTS == ts && !p.udpSeen.IsZero() && now.Sub(p.udpSeen) < dupWindow:
		return udpCopy
	}
	return udpIgnored
}

// byeAppliesLocked reports whether a bye with timestamp ts from device id would
// be honoured: the device must be in the table, and the bye at least as new as
// its newest accepted datagram and newer than a timestamp remembered for it.
// Byes of devices that are not in the table change nothing and leave no mark.
func (s *Service) byeAppliesLocked(id string, ts int64, now time.Time) bool {
	p := s.peers[id]
	return p != nil && ts >= p.udpTS && ts > s.gone.lookup(id, now)
}

func (s *Service) udpFreshLocked(p *peerEntry, now time.Time) bool {
	return !p.udpSeen.IsZero() && now.Sub(p.udpSeen) <= s.opts.Expiry
}

func (s *Service) tcpFreshLocked(p *peerEntry, now time.Time) bool {
	return !p.tcpSeen.IsZero() && now.Sub(p.tcpSeen) <= s.offlineAfter()
}

func (s *Service) onlineLocked(p *peerEntry, now time.Time) bool {
	return s.udpFreshLocked(p, now) || s.tcpFreshLocked(p, now)
}

// sourceLocked reports how the peer is currently known: "broadcast" while UDP
// announcements arrive, otherwise the source of the last successful probe.
func (s *Service) sourceLocked(p *peerEntry, now time.Time) string {
	if s.udpFreshLocked(p, now) || p.tcpSource == "" {
		return SourceBroadcast
	}
	return p.tcpSource
}

// keepLocked reports whether id must stay in the table (Options.Keep).
func (s *Service) keepLocked(id string) bool {
	return s.opts.Keep != nil && s.opts.Keep(id)
}

// rememberedLocked reports whether the table remembers device id: it is in the
// table, or it left the table within tsMemoryFor and its newest timestamp is
// still remembered.
func (s *Service) rememberedLocked(id string, now time.Time) bool {
	return s.peers[id] != nil || s.gone.lookup(id, now) > 0
}

// chargedLocked reports whether a UDP datagram that introduces device id counts
// against its source IP's allowance of new devices (newIDsPerSource per
// newIDWindow): only when the table doesn't remember the device
// (rememberedLocked) and it is not kept (Options.Keep). A LAN host can spoof any
// source IP and use up its allowance with made-up devices; the devices that were
// here within the last hour still come back with their next announcement.
// Introductions over TLS (probes, scans, Learn) are never charged: they cannot
// be spoofed cheaply.
func (s *Service) chargedLocked(id string, now time.Time) bool {
	return !s.rememberedLocked(id, now) && !s.keepLocked(id)
}

// mayIntroduceLocked reports whether a UDP datagram from src could add device
// id now (checked before the signature, so a flood of new identities from one
// address costs no signature checks once its allowance is used up). Devices in
// the table, remembered devices and kept devices (Options.Keep) are always
// allowed (chargedLocked).
func (s *Service) mayIntroduceLocked(id string, src netip.Addr, now time.Time) bool {
	return !src.IsValid() || !s.chargedLocked(id, now) || s.newIDs.available(src, now)
}

// peerLocked returns the entry for id, creating it if needed. udpSrc is the
// source IP of the UDP datagram that introduces the device, or the zero Addr for
// an introduction over TLS (probe, scan, Learn). A new device introduced over
// UDP that the table doesn't remember needs an allowance of udpSrc
// (chargedLocked). Every new device needs room in the table: when the table is
// full, the least recently seen entry that is neither kept (Options.Keep) nor
// TLS-confirmed within Expiry is evicted for it.
func (s *Service) peerLocked(id string, udpSrc netip.Addr, now time.Time) (*peerEntry, admission) {
	if p := s.peers[id]; p != nil {
		return p, admissionUnset
	}
	charge := udpSrc.IsValid() && s.chargedLocked(id, now)
	if charge && !s.newIDs.available(udpSrc, now) {
		return nil, refusedNewIDs
	}
	result := admitted
	if len(s.peers) >= maxPeers {
		victim := s.evictionVictimLocked(now)
		if victim == "" {
			return nil, refusedFull
		}
		s.removePeerLocked(victim, 0, now)
		result = admittedEvict
	}
	if charge {
		s.newIDs.allow(udpSrc, now)
	}
	p := &peerEntry{}
	s.peers[id] = p
	return p, result
}

// evictionVictimLocked returns the least recently seen entry that may be evicted
// for a newcomer: not kept (Options.Keep) and not confirmed over TLS within
// Expiry. "" if there is none.
func (s *Service) evictionVictimLocked(now time.Time) string {
	victim := ""
	var oldest time.Time
	for id, p := range s.peers {
		if !p.tcpSeen.IsZero() && now.Sub(p.tcpSeen) <= s.opts.Expiry {
			continue
		}
		if victim != "" && !p.lastSeen.Before(oldest) {
			continue
		}
		if s.keepLocked(id) {
			continue
		}
		victim, oldest = id, p.lastSeen
	}
	return victim
}

// logAdmission logs (rate-limited) why a new device was refused or what it
// replaced; udpSrc is the source IP that was charged for a refusedNewIDs. It
// must be called without s.mu held. The per-source refusal is logged at most
// once a minute in all, naming the first address it happened for: a spoofing
// host can make it happen for any number of addresses.
func (s *Service) logAdmission(a admission, udpSrc netip.Addr) {
	switch a {
	case admittedEvict:
		s.logEvery("table evict", time.Minute, "discovery: peer table full (%d devices); replacing the least recently seen devices that aren't trusted", maxPeers)
	case refusedFull:
		s.logEvery("table full", time.Minute, "discovery: peer table full (%d devices); ignoring new devices", maxPeers)
	case refusedNewIDs:
		s.logEvery("new ids", time.Minute, "discovery: too many new devices announced from %s within a minute (the address may be spoofed); ignoring more of them for now", udpSrc)
	}
}

// observeUDP records a verified announce/reply with timestamp ts from src. The
// device's newest datagram updates its info, UDP freshness and address; a prompt
// copy of it (same ts, another path) may only fill a free address slot; anything
// else changes nothing. newest reports whether the datagram was the device's
// newest, wasFresh whether the device had already been heard over UDP within
// replyUnseenAfter before it.
func (s *Service) observeUDP(info protocol.DeviceInfo, ts int64, src netip.AddrPort, now time.Time) (newest, wasFresh bool) {
	addr := netip.AddrPortFrom(src.Addr(), uint16(info.Port)).String()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false, false
	}
	switch s.udpOrderLocked(info.ID, ts, now) {
	case udpIgnored:
		s.mu.Unlock()
		return false, false
	case udpCopy:
		if s.peers[info.ID].fill(addr, now) {
			s.markDirtyLocked()
		}
		s.mu.Unlock()
		return false, false
	}
	p, adm := s.peerLocked(info.ID, src.Addr(), now)
	if p == nil {
		s.mu.Unlock()
		s.logAdmission(adm, src.Addr())
		return false, false
	}
	s.gone.forget(info.ID)
	wasFresh = !p.udpSeen.IsZero() && now.Sub(p.udpSeen) < replyUnseenAfter
	p.info = info
	p.udpTS = ts
	p.udpSeen = now
	p.udpSrc = src
	p.lastSeen = now
	p.confirm(addr, now, true, s.opts.Expiry)
	s.markDirtyLocked()
	s.mu.Unlock()
	s.logAdmission(adm, src.Addr())
	return true, wasFresh
}

// observeTCPLocked records an authenticated confirmation (probe, scan hit or
// learned contact) of info at addr (ip:port). A new device introduced this way
// is not charged to any address's allowance of new devices (chargedLocked); it
// still needs room in the table. It returns nil when the device is new and was
// not admitted (see peerLocked); the caller logs the admission with
// logAdmission once it released s.mu.
func (s *Service) observeTCPLocked(info protocol.DeviceInfo, addr string, source string, now time.Time) (*peerEntry, admission) {
	p, adm := s.peerLocked(info.ID, netip.Addr{}, now)
	if p == nil {
		return nil, adm
	}
	p.info = info
	p.tcpSeen = now
	p.tcpSource = source
	p.lastSeen = now
	p.confirm(addr, now, false, s.opts.Expiry)
	s.markDirtyLocked()
	return p, adm
}

// removePeerLocked forgets a peer and its non-manual probe targets (manual
// addresses stay and are re-probed, so the device comes back when reachable).
// The newest timestamp accepted from it (or ts, if newer: a bye's) is remembered
// for tsMemoryFor, so its older datagrams cannot bring it back.
func (s *Service) removePeerLocked(id string, ts int64, now time.Time) {
	if p := s.peers[id]; p != nil {
		ts = max(ts, p.udpTS)
	}
	s.gone.remember(id, ts, now)
	delete(s.peers, id)
	delete(s.replies, id)
	for addr, t := range s.targets {
		if t.id == id && t.source != SourceManual {
			delete(s.targets, addr)
		}
	}
	s.markDirtyLocked()
}

// expiryLoop periodically drops stale peers, addresses, targets, remembered
// timestamps and limiter state.
func (s *Service) expiryLoop() {
	t := time.NewTicker(s.expiryTick())
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case now := <-t.C:
			s.expire(now)
		}
	}
}

// expiryTick is a quarter of the shortest freshness window, between 50 ms and 1 s.
func (s *Service) expiryTick() time.Duration {
	d := min(s.opts.Expiry, s.offlineAfter()) / 4
	return min(max(d, 50*time.Millisecond), time.Second)
}

func (s *Service) expire(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	keep := max(s.opts.Expiry, s.offlineAfter())
	for id, p := range s.peers {
		if !s.onlineLocked(p, now) || len(p.addrs) == 0 {
			s.removePeerLocked(id, 0, now)
			continue
		}
		first := p.addrs[0].addr
		p.addrs = slices.DeleteFunc(p.addrs, func(a addrEntry) bool { return now.Sub(a.seen) > keep })
		switch {
		case len(p.addrs) == 0: // nothing left to contact it at
			s.removePeerLocked(id, 0, now)
		case p.addrs[0].addr != first:
			s.markDirtyLocked()
		}
	}
	for addr, t := range s.targets {
		if t.source != SourceManual && !t.busy && now.Sub(t.lastOK) > s.offlineAfter() {
			delete(s.targets, addr)
		}
	}
	for id, at := range s.replies {
		if now.Sub(at) >= replyMinGap {
			delete(s.replies, id)
		}
	}
	s.gone.expire(now)
	s.newIDs.expire(now)
}

// Peers returns online peers sorted by name (case-insensitive), then ID.
func (s *Service) Peers() []Peer {
	now := time.Now()
	s.mu.Lock()
	out := make([]Peer, 0, len(s.peers))
	for _, p := range s.peers {
		if s.onlineLocked(p, now) {
			out = append(out, s.exportLocked(p, now))
		}
	}
	s.mu.Unlock()
	slices.SortFunc(out, comparePeers)
	return out
}

// Lookup returns an online peer by ID.
func (s *Service) Lookup(id string) (Peer, bool) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.peers[id]
	if p == nil || !s.onlineLocked(p, now) {
		return Peer{}, false
	}
	return s.exportLocked(p, now), true
}

// exportLocked copies a table entry into a Peer.
func (s *Service) exportLocked(p *peerEntry, now time.Time) Peer {
	addrs := make([]string, len(p.addrs))
	for i, a := range p.addrs {
		addrs[i] = a.addr
	}
	return Peer{Info: p.info, Addrs: addrs, Source: s.sourceLocked(p, now), LastSeen: p.lastSeen}
}

func comparePeers(a, b Peer) int {
	if c := strings.Compare(strings.ToLower(a.Info.Name), strings.ToLower(b.Info.Name)); c != 0 {
		return c
	}
	return strings.Compare(a.Info.ID, b.Info.ID)
}

// peerSig is the user-visible part of an online peer; OnChange fires only when the
// list of signatures changes.
type peerSig struct {
	info   protocol.DeviceInfo
	addr   string
	source string
}

// signature returns the visible state of all online peers, sorted by ID.
func (s *Service) signature(now time.Time) []peerSig {
	s.mu.Lock()
	sig := make([]peerSig, 0, len(s.peers))
	for _, p := range s.peers {
		if !s.onlineLocked(p, now) {
			continue
		}
		ps := peerSig{info: p.info, source: s.sourceLocked(p, now)}
		if len(p.addrs) > 0 {
			ps.addr = p.addrs[0].addr
		}
		sig = append(sig, ps)
	}
	s.mu.Unlock()
	slices.SortFunc(sig, func(a, b peerSig) int { return strings.Compare(a.info.ID, b.info.ID) })
	return sig
}

func (s *Service) markDirtyLocked() { signal(s.dirtyCh) }

// notifyLoop calls OnChange when the visible peer state changed, at most once per
// notifyMinGap (changes during the pause are coalesced into one call).
func (s *Service) notifyLoop() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.dirtyCh:
		}
		sig := s.signature(time.Now())
		if slices.Equal(sig, s.lastSignature) {
			continue
		}
		s.lastSignature = sig
		if s.opts.OnChange != nil {
			s.opts.OnChange()
		}
		if !sleepCtx(s.ctx, notifyMinGap) {
			return
		}
	}
}
