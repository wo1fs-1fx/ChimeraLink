package discovery

import (
	"cmp"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"chimeralink/internal/protocol"
)

var (
	multicastGroup    = netip.MustParseAddr(protocol.MulticastGroup)
	multicastGroupUDP = &net.UDPAddr{IP: net.ParseIP(protocol.MulticastGroup)}
	limitedBroadcast  = netip.AddrFrom4([4]byte{255, 255, 255, 255})
)

// destKind classifies an announcement destination.
type destKind uint8

const (
	destMulticast destKind = iota // the group, sent out of one interface
	destBroadcast                 // directed or limited broadcast
	destUnicast                   // extra target, reply or unicast bye
)

// dest is one datagram destination.
type dest struct {
	addr netip.AddrPort
	kind destKind
	ifi  *net.Interface // outgoing interface for destMulticast
}

func (d dest) String() string {
	if d.ifi != nil {
		return d.addr.String() + " via " + d.ifi.Name
	}
	return d.addr.String()
}

// joinedIface records a multicast membership and the interface state it was made
// with, so address changes (DHCP, Wi-Fi reconnect) trigger a fresh join.
type joinedIface struct {
	ifi net.Interface
	sig string
}

// announceLoop sends the startup query, then periodic and on-demand announcements,
// re-checking the interfaces as it goes. The startup query is repeated until one
// could actually be built (e.g. Self().Port is still 0 while the app starts its
// peer server).
func (s *Service) announceLoop() {
	queryOwed := !s.announce(protocol.AnnounceHello, true)
	t := time.NewTimer(s.nextAnnounceDelay())
	defer t.Stop()
	for {
		query := queryOwed
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		case <-s.announceCh:
			query = s.pendingQuery.Swap(false) || query
		}
		s.maybeRescan(time.Now())
		if s.announce(protocol.AnnounceHello, query) && query {
			queryOwed = false
		}
		t.Reset(s.nextAnnounceDelay())
	}
}

// nextAnnounceDelay is Interval with ±20 % jitter (±1 s for the 5 s default).
func (s *Service) nextAnnounceDelay() time.Duration {
	iv := s.opts.Interval
	j := iv / 5
	if j <= 0 {
		return iv
	}
	return iv - j + time.Duration(rand.Int64N(int64(2*j)+1))
}

// announce sends one announcement round to every destination and reports whether
// an announcement could be built. While bound to a fallback port every
// announcement is a query: peers cannot reach our port with their periodic
// announcements, so we rely on their unicast replies.
func (s *Service) announce(typ protocol.AnnounceType, query bool) bool {
	b, ok := s.payload(typ, query || s.fallbackPort, "")
	if !ok {
		return false
	}
	for _, d := range s.destinations() {
		if s.ctx.Err() != nil {
			break
		}
		s.send(b, d)
	}
	return true
}

// payload builds a signed datagram carrying this device's current info and
// addresses (one timestamp for all the copies sent from it); to is the device a
// reply answers ("" for announcements). It returns false (and logs,
// rate-limited) when our own info cannot be announced or this device has no
// address to announce from.
func (s *Service) payload(typ protocol.AnnounceType, query bool, to string) ([]byte, bool) {
	dev, err := s.selfInfo()
	if err != nil {
		s.logEvery("self", time.Minute, "discovery: not announcing: %v", err)
		return nil, false
	}
	addrs := s.addrs()
	if len(addrs) == 0 {
		s.logEvery("addrs", time.Minute, "discovery: not announcing: this device has no IPv4 address on a network interface ChimeraLink uses")
		return nil, false
	}
	b, err := s.marshalAnnouncement(typ, query, to, addrs, dev)
	if err != nil {
		s.logEvery("self", time.Minute, "discovery: not announcing: %v", err)
		return nil, false
	}
	s.lastSelf.Store(&dev)
	return b, true
}

// selfInfo returns Self() normalised the way receivers will see it.
func (s *Service) selfInfo() (protocol.DeviceInfo, error) {
	dev := s.opts.Self()
	dev.Protocol = protocol.Version
	if sanitizeName(dev.Name) == "" && protocol.ValidDeviceID(dev.ID) {
		dev.Name = "ChimeraLink " + strings.ToUpper(dev.ID[:4]+"-"+dev.ID[4:8])
	}
	clean, err := sanitizeDevice(dev)
	if err != nil {
		return protocol.DeviceInfo{}, fmt.Errorf("own device info is incomplete: %w", err)
	}
	return clean, nil
}

// addrs returns this device's addresses for the "addrs" field (see ownAddrs).
func (s *Service) addrs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.selfAddrs // replaced, never modified: safe to share
}

// ownAddrs returns the "addrs" of our datagrams: the IPv4 addresses of the
// interfaces in list, then the loopback addresses when we talk over loopback
// (Options.Loopback or a loopback extra target; 127.0.0.1 if no loopback
// interface is listed), at most maxOwnAddrs in all. Receivers drop datagrams
// whose source IP is not listed, so the addresses are ranked before the cap
// keeps the first ones: route (the address the kernel uses for the IPv4 default
// route, see defaultRouteAddr; ignored when it is not in list) first, then the
// addresses of interfaces with physical-looking names (physicalNamePrefixes),
// then the other interfaces' and last those of bridges and virtual interfaces
// (virtualNamePrefixes); within a rank in list order (interface name, then the
// operating system's order). An address on several interfaces takes its best
// rank. Loopback addresses are always kept (they come last).
func ownAddrs(list []ifaceAddrs, loopback bool, route netip.Addr) []string {
	type ranked struct {
		addr string
		rank int
	}
	var out []ranked
	var lo []string
	index := make(map[string]int) // position in out
	for _, ia := range list {
		rank := nameRank(ia.ifi.Name)
		for _, p := range ia.prefixes {
			a := p.Addr().Unmap()
			if !a.Is4() {
				continue
			}
			v := a.String()
			if a.IsLoopback() {
				if loopback && !slices.Contains(lo, v) {
					lo = append(lo, v)
				}
				continue
			}
			r := rank
			if a == route {
				r = rankRoute
			}
			if i, ok := index[v]; ok {
				out[i].rank = min(out[i].rank, r)
				continue
			}
			index[v] = len(out)
			out = append(out, ranked{addr: v, rank: r})
		}
	}
	slices.SortStableFunc(out, func(a, b ranked) int { return cmp.Compare(a.rank, b.rank) })
	if loopback && len(lo) == 0 {
		lo = []string{"127.0.0.1"}
	}
	if len(lo) > maxOwnAddrs {
		lo = lo[:maxOwnAddrs]
	}
	if keep := maxOwnAddrs - len(lo); len(out) > keep {
		out = out[:keep]
	}
	if len(out)+len(lo) == 0 {
		return nil
	}
	addrs := make([]string, 0, len(out)+len(lo))
	for _, r := range out {
		addrs = append(addrs, r.addr)
	}
	return append(addrs, lo...)
}

// sourcesListed decides which multicast and directed-broadcast copies may be
// sent through interface ia: receivers drop a copy whose source IP is not in our
// "addrs" (listed), and the kernel picks the source. A multicast copy sent out
// of an interface leaves from the interface's first IPv4 address, and a
// subnet's directed broadcast from the interface's first address in that
// subnet. It returns whether a multicast copy may go out of ia, and the directed
// broadcast addresses of ia whose copies may be sent.
func sourcesListed(ia ifaceAddrs, listed map[netip.Addr]bool) (multicast bool, broadcasts []netip.Addr) {
	if len(ia.prefixes) > 0 {
		multicast = listed[ia.prefixes[0].Addr().Unmap()]
	}
	var seen []netip.Addr
	for _, p := range ia.prefixes {
		b, ok := directedBroadcast(p)
		if !ok || slices.Contains(seen, b) {
			continue // the subnet's first address is its source
		}
		seen = append(seen, b)
		if listed[p.Addr().Unmap()] {
			broadcasts = append(broadcasts, b)
		}
	}
	return multicast, broadcasts
}

// destinations returns the current announcement destinations: the group once per
// multicast interface, the broadcast addresses and the extra targets.
func (s *Service) destinations() []dest {
	s.mu.Lock()
	defer s.mu.Unlock()
	ds := make([]dest, 0, len(s.mcIfaces)+len(s.bcAddrs)+len(s.extra))
	group := netip.AddrPortFrom(multicastGroup, uint16(s.opts.Port))
	for _, ifi := range s.mcIfaces {
		ds = append(ds, dest{addr: group, kind: destMulticast, ifi: &ifi})
	}
	for _, b := range s.bcAddrs {
		ds = append(ds, dest{addr: b, kind: destBroadcast})
	}
	for _, e := range s.extra {
		ds = append(ds, dest{addr: e, kind: destUnicast})
	}
	return ds
}

// send writes one datagram and records the outcome. Errors are never fatal.
func (s *Service) send(b []byte, d dest) {
	s.sendMu.Lock()
	var err error
	switch {
	case s.sendClosed:
		err = errClosed
	case s.conn == nil:
		err = errNoSocket
	default:
		_ = s.conn.SetWriteDeadline(time.Now().Add(sendTimeout))
		err = s.writeLocked(b, d)
	}
	s.sendMu.Unlock()
	if errors.Is(err, errClosed) || errors.Is(err, errNoSocket) {
		return
	}
	s.recordSend(d, err)
}

// writeLocked writes one datagram; s.sendMu must be held because the multicast
// interface is a per-socket setting.
func (s *Service) writeLocked(b []byte, d dest) error {
	if d.ifi != nil {
		if err := s.pc.SetMulticastInterface(d.ifi); err != nil {
			return err
		}
	}
	_, err := s.conn.WriteToUDPAddrPort(b, d.addr)
	return err
}

// recordSend updates the counters and logs failures at most once per minute per
// destination. A failed multicast/broadcast send hints at an interface change.
func (s *Service) recordSend(d dest, err error) {
	if err == nil {
		s.sent.Add(1)
		return
	}
	s.sendErrors.Add(1)
	msg := d.String() + ": " + err.Error()
	s.mu.Lock()
	s.lastErr = msg
	s.mu.Unlock()
	if d.kind != destUnicast {
		s.needRescan.Store(true)
	}
	s.logEvery("send "+d.String(), time.Minute, "discovery: send to %s failed: %v", d, err)
}

// maybeRescan re-checks the interfaces every 30 s, on Refresh, soon after a send
// failure, every round while no interface was usable, and whenever the
// interfaces or their addresses changed (DHCP, another network): receivers only
// accept datagrams from an address listed in "addrs", so the list must follow
// address changes before the next announcement.
func (s *Service) maybeRescan(now time.Time) {
	since := now.Sub(s.lastRescan)
	due := s.forceRescan.Swap(false) || since >= rescanEvery ||
		((s.noInterfaces || s.needRescan.Load()) && since >= min(rescanMinGap, s.opts.Interval))
	list := s.listIfaces()
	if due || listSignature(list) != s.listSig {
		s.rescanWith(list, now)
	}
}

// listSignature identifies an interface list (names, flags and addresses).
func listSignature(list []ifaceAddrs) string {
	var b strings.Builder
	for _, ia := range list {
		b.WriteString(ia.signature())
		b.WriteByte(';')
	}
	return b.String()
}

// rescan enumerates the suitable interfaces and applies them (rescanWith).
func (s *Service) rescan(now time.Time) { s.rescanWith(s.listIfaces(), now) }

// rescanWith recomputes our own addresses (ownAddrs, with the default-route
// address looked up again), syncs the multicast memberships with the interface
// list, and recomputes the multicast interfaces and broadcast destinations: only
// those whose copies leave from a listed address (sourcesListed). It runs on the
// announce goroutine (or in Start before that goroutine exists).
func (s *Service) rescanWith(list []ifaceAddrs, now time.Time) {
	s.lastRescan = now
	s.listSig = listSignature(list)
	s.needRescan.Store(false)
	route := s.defaultRoute()
	addrs := ownAddrs(list, s.loopbackOK, route)
	listed := make(map[netip.Addr]bool, len(addrs))
	for _, a := range addrs {
		if ip, err := netip.ParseAddr(a); err == nil {
			listed[ip] = true
		}
	}
	port := uint16(s.opts.Port)
	var mc []net.Interface
	var bc []netip.AddrPort
	var names []string
	for _, ia := range list {
		used := false
		multicast, broadcasts := sourcesListed(ia, listed)
		if !s.opts.NoMulticast && ia.ifi.Flags&net.FlagMulticast != 0 && multicast {
			mc = append(mc, ia.ifi)
			used = true
		}
		if !s.opts.NoBroadcast && ia.ifi.Flags&net.FlagBroadcast != 0 {
			for _, b := range broadcasts {
				if ap := netip.AddrPortFrom(b, port); !slices.Contains(bc, ap) {
					bc = append(bc, ap)
				}
				used = true
			}
		}
		if used {
			names = append(names, ia.ifi.Name)
		}
	}
	// The limited broadcast follows the default route and leaves from its address.
	if len(bc) > 0 && listed[route] {
		bc = append(bc, netip.AddrPortFrom(limitedBroadcast, port))
	}
	joined := s.syncMembership(list)
	slices.Sort(names)
	names = slices.Compact(names)
	// Nothing to announce on (cable unplugged, Wi-Fi off): look again every round
	// so discovery resumes as soon as the network is back.
	s.noInterfaces = len(names) == 0 && !(s.opts.NoMulticast && s.opts.NoBroadcast)

	s.mu.Lock()
	s.mcIfaces, s.bcAddrs, s.ifNames, s.multicastJoined = mc, bc, names, joined > 0
	s.selfAddrs = addrs
	s.mu.Unlock()
}

// syncMembership joins the group on new (or changed) multicast interfaces and
// leaves it on vanished ones. Failed joins are retried at the next re-check.
// It returns the number of interfaces with a membership.
func (s *Service) syncMembership(list []ifaceAddrs) int {
	if s.opts.NoMulticast || s.pc == nil {
		return 0
	}
	current := make(map[int]bool, len(list))
	for _, ia := range list {
		if ia.ifi.Flags&net.FlagMulticast == 0 {
			continue
		}
		ifi := ia.ifi
		sig := ia.signature()
		current[ifi.Index] = true
		if j, ok := s.joined[ifi.Index]; ok {
			if j.sig == sig {
				continue
			}
			// Addresses or flags changed: leave and re-join so the network learns
			// about the membership again (IGMP report).
			_ = s.pc.LeaveGroup(&j.ifi, multicastGroupUDP)
			delete(s.joined, ifi.Index)
		}
		if err := s.pc.JoinGroup(&ifi, multicastGroupUDP); err != nil && !isAddrInUse(err) {
			s.logEvery("join "+ifi.Name, time.Minute, "discovery: cannot join multicast group on %s: %v", ifi.Name, err)
			continue
		}
		s.joined[ifi.Index] = joinedIface{ifi: ifi, sig: sig}
	}
	for idx, j := range s.joined {
		if !current[idx] {
			_ = s.pc.LeaveGroup(&j.ifi, multicastGroupUDP)
			delete(s.joined, idx)
		}
	}
	return len(s.joined)
}

// byePlan returns the bye datagram and its destinations: every announcement path
// plus a unicast copy to UDP peers whose source port is not the discovery port
// (they only hear us through unicast). It does not call Self: the bye reuses the
// last announced info, so Close cannot deadlock against the app's locks. Its
// timestamp is newer than every announcement this service sent.
func (s *Service) byePlan() ([]byte, []dest) {
	info := s.lastSelf.Load()
	addrs := s.addrs()
	if info == nil || len(addrs) == 0 {
		return nil, nil
	}
	b, err := s.marshalAnnouncement(protocol.AnnounceBye, false, "", addrs, *info)
	if err != nil {
		return nil, nil
	}
	ds := s.destinations()
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, p := range s.peers {
		src := p.udpSrc
		if n >= maxByeUnicast || !src.IsValid() || int(src.Port()) == s.opts.Port || !s.udpFreshLocked(p, now) {
			continue
		}
		d := dest{addr: src, kind: destUnicast}
		if !slices.ContainsFunc(ds, func(x dest) bool { return x.addr == src }) {
			ds = append(ds, d)
			n++
		}
	}
	return b, ds
}
