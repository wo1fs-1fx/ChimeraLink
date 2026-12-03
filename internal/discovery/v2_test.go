package discovery

// Tests of discovery v2 (docs/SPEC.md §2.2): signed addresses and source check,
// replies bound to their recipient, the hour-long memory of devices that left
// the table, byes of unknown devices, the bounded table (eviction, per-source
// limit on new devices, sybil floods) and names that look like device IDs.

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"chimeralink/internal/protocol"
)

// TestSourceMustBeListed: a device's datagrams count only from the addresses it
// signs as its own; from any other source IP they are invalid, whatever their
// type, and the first one is logged (rate-limited).
func TestSourceMustBeListed(t *testing.T) {
	logs := newLogSink(t)
	self := newSelf(t, "Me", 50321)
	s := New(Options{Self: self.get, Signer: self.priv, Logf: logs.logf})
	defer s.Close()
	mac := newTestPeer(t, "MacBook Pro", 50001, "192.168.1.10", "10.0.0.10")
	t0 := time.Now()
	for i, b := range [][]byte{
		mac.datagram(t, protocol.AnnounceHello, false),
		mac.datagram(t, protocol.AnnounceHello, true),
		mac.reply(t, self.id),
		mac.datagram(t, protocol.AnnounceBye, false),
	} {
		s.handleDatagram(b, ap("192.168.1.66:47474"), t0.Add(time.Duration(i)*time.Second))
		s.handleDatagram(b, ap("10.0.0.11:47474"), t0.Add(time.Duration(i)*time.Second))
	}
	if received, invalid, _ := counters(s); received != 0 || invalid != 8 || len(s.peers) != 0 {
		t.Fatalf("received %d invalid %d peers %d", received, invalid, len(s.peers))
	}
	want := `discovery: ignoring announcements for "MacBook Pro" from 192.168.1.66: that address isn't one the device announces as its own (relayed, or a NAT in between)`
	if got := logs.String(); got != want {
		t.Fatalf("log:\n%s\nwant:\n%s", got, want)
	}
	// From its own addresses they count, and the address is source IP + port.
	s.handleDatagram(mac.datagram(t, protocol.AnnounceHello, false), ap("10.0.0.10:40000"), t0.Add(5*time.Second))
	if p, ok := entry(s, mac.id); !ok || !slices.Equal(addrList(p), []string{"10.0.0.10:50001"}) {
		t.Fatalf("from its own address: %v (ok=%v)", addrList(p), ok)
	}
}

// TestRepliesAreBoundToTheirRecipient: a reply counts only at the device it
// answers: a genuine reply to another device is invalid even when it comes from
// the replier's own address.
func TestRepliesAreBoundToTheirRecipient(t *testing.T) {
	self := newSelf(t, "Me", 50322)
	s := tableService(t, self)
	mac := newTestPeer(t, "MacBook Pro", 50001, "192.168.1.10")
	attacker := newTestKey(t)
	src := ap("192.168.1.10:47474")
	t0 := time.Now()
	s.handleDatagram(mac.reply(t, attacker.id), src, t0)
	if _, ok := entry(s, mac.id); ok {
		t.Fatal("a reply to another device was accepted")
	}
	if _, invalid, _ := counters(s); invalid != 1 {
		t.Fatalf("invalid = %d", invalid)
	}
	s.handleDatagram(mac.reply(t, self.id), src, t0.Add(time.Second))
	if _, ok := entry(s, mac.id); !ok {
		t.Fatal("a reply to us was not accepted")
	}
}

// TestByesOfUnknownDevicesLeaveNoMark: byes of devices that are not in the table
// are dropped before the signature check and remembered nowhere, so a flood of
// them (fresh keys) cannot push out the timestamp a real device left behind.
func TestByesOfUnknownDevicesLeaveNoMark(t *testing.T) {
	s := tableService(t, newSelf(t, "Me", 50323))
	mac := newTestPeer(t, "MacBook Pro", 50001, "192.168.1.10")
	t0 := time.Now()
	ann := mac.datagram(t, protocol.AnnounceHello, false)
	s.handleDatagram(ann, ap("192.168.1.10:47474"), t0)
	s.handleDatagram(mac.datagram(t, protocol.AnnounceBye, false), ap("192.168.1.10:47474"), t0.Add(time.Second))
	if _, ok := entry(s, mac.id); ok {
		t.Fatal("bye ignored")
	}
	received0, invalid0, ignored0 := counters(s)
	n := maxRemembered + 10
	for i := range n {
		k := newTestPeer(t, "x", 1, "192.168.1.66")
		s.handleDatagram(k.datagram(t, protocol.AnnounceBye, false), ap("192.168.1.66:47474"), t0.Add(2*time.Second+time.Duration(i)*time.Microsecond))
	}
	if received, invalid, ignored := counters(s); received != received0 || invalid != invalid0 || ignored-ignored0 != uint64(n) {
		t.Fatalf("counters received %d->%d invalid %d->%d ignored %d->%d", received0, received, invalid0, invalid, ignored0, ignored)
	}
	if s.gone.len() != 1 {
		t.Fatalf("%d remembered devices, want 1 (the Mac)", s.gone.len())
	}
	s.handleDatagram(ann, ap("192.168.1.10:47474"), t0.Add(3*time.Second))
	if _, ok := entry(s, mac.id); ok {
		t.Fatal("a replayed older announcement brought the Mac back")
	}
}

// keepSet is a concurrency-safe Options.Keep.
type keepSet struct {
	mu  sync.Mutex
	ids map[string]bool
}

func (k *keepSet) add(ids ...string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.ids == nil {
		k.ids = make(map[string]bool)
	}
	for _, id := range ids {
		k.ids[id] = true
	}
}

func (k *keepSet) keep(id string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.ids[id]
}

// keptService is a never-started service whose Options.Keep is keep.
func keptService(t *testing.T, self *selfInfo, keep *keepSet, logs *logSink) *Service {
	t.Helper()
	s := New(Options{Self: self.get, Signer: self.priv, Loopback: true, Logf: logs.logf, Keep: keep.keep})
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// nthAddr returns a distinct address 10.<base>.x.y for i.
func nthAddr(base, i int) string { return fmt.Sprintf("10.%d.%d.%d", base, i>>8&255, i&255) }

// TestFullTableEvictsLeastRecentlySeen: when the table is full, a newcomer takes
// the place of the least recently seen device that is neither kept
// (Options.Keep) nor confirmed over TLS within Expiry; the evicted device's
// timestamp is remembered; with nothing evictable newcomers are refused.
func TestFullTableEvictsLeastRecentlySeen(t *testing.T) {
	logs := newLogSink(t)
	var keep keepSet
	s := keptService(t, newSelf(t, "Me", 50324), &keep, logs)
	t0 := time.Now()
	// The trusted Mac is the least recently seen device of all...
	mac := newTestPeer(t, "Trusted Mac", 50001, "10.0.0.1")
	keep.add(mac.id)
	s.handleDatagram(mac.datagram(t, protocol.AnnounceHello, false), ap("10.0.0.1:47474"), t0)
	// ...then a device confirmed over TLS (an authenticated offer)...
	learned := devInfo(testID(0x77), "Learned PC", 4000)
	s.mu.Lock()
	s.observeTCPLocked(learned, "10.0.0.2:4000", SourceLearned, t0.Add(time.Millisecond))
	s.mu.Unlock()
	// ...then ordinary devices, each from its own address, until the table is full.
	fillers := make([]*testPeer, maxPeers-2)
	for i := range fillers {
		fillers[i] = newTestPeer(t, fmt.Sprintf("Filler %d", i), 4000, nthAddr(1, i))
		s.handleDatagram(fillers[i].datagram(t, protocol.AnnounceHello, false), ap(nthAddr(1, i)+":4000"), t0.Add(time.Duration(2+i)*time.Millisecond))
	}
	if len(s.peers) != maxPeers {
		t.Fatalf("%d devices, want a full table (%d)", len(s.peers), maxPeers)
	}
	has := func(id string) bool { _, ok := entry(s, id); return ok }

	now := t0.Add(time.Second)
	newcomer := newTestPeer(t, "Newcomer", 4000, "10.2.0.1")
	s.handleDatagram(newcomer.datagram(t, protocol.AnnounceHello, false), ap("10.2.0.1:4000"), now)
	if !has(newcomer.id) || has(fillers[0].id) || !has(mac.id) || !has(learned.ID) || len(s.peers) != maxPeers {
		t.Fatalf("newcomer %v, least recently seen filler %v, trusted %v, TLS-confirmed %v, %d devices",
			has(newcomer.id), has(fillers[0].id), has(mac.id), has(learned.ID), len(s.peers))
	}
	if !strings.Contains(logs.String(), "peer table full") {
		t.Errorf("eviction not logged:\n%s", logs)
	}
	// The evicted device's timestamp is remembered: its replayed datagram stays
	// out, a newer one comes back (in place of the next least recently seen).
	if _, _, ok := remembered(s, fillers[0].id); !ok {
		t.Fatal("the evicted device's timestamp is not remembered")
	}
	old := fillers[0].datagram(t, protocol.AnnounceHello, false)   // newer than the evicted entry...
	newer := fillers[0].datagram(t, protocol.AnnounceHello, false) // ...but older than this one
	s.handleDatagram(newer, ap(nthAddr(1, 0)+":4000"), now.Add(time.Millisecond))
	if !has(fillers[0].id) || has(fillers[1].id) {
		t.Fatalf("evicted device back %v, next least recently seen gone %v", has(fillers[0].id), !has(fillers[1].id))
	}
	s.handleDatagram(old, ap(nthAddr(1, 0)+":4000"), now.Add(2*time.Millisecond))
	if p, _ := entry(s, fillers[0].id); p.udpTS == 0 || p.udpSeen.Equal(now.Add(2*time.Millisecond)) {
		t.Fatal("an older datagram of a returned device was applied")
	}

	// Once the TLS confirmation is older than Expiry, that device can be evicted too
	// (it is now the least recently seen); the trusted Mac never is.
	later := t0.Add(s.opts.Expiry + time.Second)
	newcomer2 := newTestPeer(t, "Newcomer 2", 4000, "10.2.0.2")
	s.handleDatagram(newcomer2.datagram(t, protocol.AnnounceHello, false), ap("10.2.0.2:4000"), later)
	if !has(newcomer2.id) || has(learned.ID) || !has(mac.id) {
		t.Fatalf("newcomer 2 %v, stale TLS-confirmed device kept %v, trusted Mac %v", has(newcomer2.id), has(learned.ID), has(mac.id))
	}

	// With every device kept, newcomers are refused.
	s.mu.Lock()
	for id := range s.peers {
		keep.add(id)
	}
	s.mu.Unlock()
	refused := newTestPeer(t, "Refused", 4000, "10.2.0.3")
	s.handleDatagram(refused.datagram(t, protocol.AnnounceHello, false), ap("10.2.0.3:4000"), later.Add(time.Second))
	if has(refused.id) || len(s.peers) != maxPeers {
		t.Fatalf("newcomer admitted into a table of kept devices (%d devices)", len(s.peers))
	}
	if !strings.Contains(logs.String(), "ignoring new devices") {
		t.Errorf("refusal not logged:\n%s", logs)
	}
	// TLS confirmations are subject to the same rule: a probed newcomer is
	// refused as well, with an error that says so.
	s.mu.Lock()
	s.targets["10.2.0.4:4000"] = &target{addr: "10.2.0.4:4000", source: SourceManual}
	s.mu.Unlock()
	if _, err := s.applyProbe("10.2.0.4:4000", devInfo(testID(0x78), "Probed", 4000), nil, false); !errors.Is(err, errTableFull) {
		t.Fatalf("probed newcomer: %v", err)
	}
	if _, ok := entry(s, testID(0x78)); ok {
		t.Fatal("probed newcomer admitted into a table of kept devices")
	}
}

// TestNewDevicesPerSourceAreLimited: UDP datagrams from one source IP may
// introduce at most newIDsPerSource new devices per newIDWindow; beyond that its
// new devices are dropped before the signature check. Devices it introduced
// earlier, kept devices, other addresses and devices introduced over TLS are not
// affected.
func TestNewDevicesPerSourceAreLimited(t *testing.T) {
	logs := newLogSink(t)
	var keep keepSet
	s := keptService(t, newSelf(t, "Me", 50325), &keep, logs)
	const ip = "192.168.1.66"
	src := ap(ip + ":47474")
	t0 := time.Now()
	devs := make([]*testPeer, newIDsPerSource+4)
	for i := range devs {
		devs[i] = newTestPeer(t, fmt.Sprintf("Sybil %d", i), 4000, ip)
		s.handleDatagram(devs[i].datagram(t, protocol.AnnounceHello, false), src, t0.Add(time.Duration(i)*time.Second))
	}
	for i, d := range devs {
		if _, ok := entry(s, d.id); ok != (i < newIDsPerSource) {
			t.Fatalf("device %d admitted = %v", i, ok)
		}
	}
	if received, invalid, ignored := counters(s); received != newIDsPerSource || invalid != 0 || ignored != 4 {
		t.Fatalf("received %d invalid %d ignored %d", received, invalid, ignored)
	}
	// Devices it already introduced still update.
	s.handleDatagram(devs[0].datagram(t, protocol.AnnounceHello, false), src, t0.Add(30*time.Second))
	if p, _ := entry(s, devs[0].id); !p.udpSeen.Equal(t0.Add(30 * time.Second)) {
		t.Fatal("a known device from a limited address was not updated")
	}
	// Trusted (kept) devices are exempt.
	mac := newTestPeer(t, "Trusted Mac", 50001, ip)
	keep.add(mac.id)
	s.handleDatagram(mac.datagram(t, protocol.AnnounceHello, false), src, t0.Add(31*time.Second))
	if _, ok := entry(s, mac.id); !ok {
		t.Fatal("a kept device was limited")
	}
	// Other addresses are not affected.
	neighbour := newTestPeer(t, "Neighbour", 4000, "192.168.1.67")
	s.handleDatagram(neighbour.datagram(t, protocol.AnnounceHello, false), ap("192.168.1.67:47474"), t0.Add(32*time.Second))
	if _, ok := entry(s, neighbour.id); !ok {
		t.Fatal("another address was limited")
	}
	// Each introduction counts for newIDWindow: one minute after the first, one
	// more device may come in, the next one not yet.
	at := t0.Add(newIDWindow)
	s.handleDatagram(devs[newIDsPerSource].datagram(t, protocol.AnnounceHello, false), src, at)
	s.handleDatagram(devs[newIDsPerSource+1].datagram(t, protocol.AnnounceHello, false), src, at)
	if _, ok := entry(s, devs[newIDsPerSource].id); !ok {
		t.Fatal("no new device allowed after the window passed")
	}
	if _, ok := entry(s, devs[newIDsPerSource+1].id); ok {
		t.Fatal("more than newIDsPerSource new devices within a window")
	}
	const line = "discovery: too many new devices announced from 192.168.1.66 within a minute (the address may be spoofed); ignoring more of them for now"
	if n := strings.Count(logs.String(), line); n != 1 {
		t.Errorf("logged %d times, want 1:\n%s", n, logs)
	}
	// The limiter forgets idle addresses.
	s.expire(at.Add(2 * newIDWindow))
	if len(s.newIDs.recent) != 0 {
		t.Fatalf("%d addresses still tracked", len(s.newIDs.recent))
	}

	// Devices confirmed over TLS (authenticated offers, probes, scans) are not
	// charged to their address, and do not use up its allowance for UDP.
	learned := 0
	for i := range newIDsPerSource + 3 {
		id := testID(0x1000 + i)
		s.Learn(devInfo(id, fmt.Sprintf("Learned %d", i), 4000), "192.168.1.70")
		if _, ok := s.Lookup(id); ok {
			learned++
		}
	}
	if learned != newIDsPerSource+3 {
		t.Fatalf("%d of %d devices learned from one address", learned, newIDsPerSource+3)
	}
	if !s.newIDs.available(netip.MustParseAddr("192.168.1.70"), time.Now()) {
		t.Fatal("devices learned over TLS used up the address's allowance")
	}
}

// TestSourceLimiterIsBounded: at most maxSources addresses are tracked.
func TestSourceLimiterIsBounded(t *testing.T) {
	var l sourceLimiter
	t0 := time.Now()
	for i := range maxSources + 10 {
		if !l.allow(netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}), t0) {
			t.Fatalf("address %d limited", i)
		}
	}
	if len(l.recent) > maxSources {
		t.Fatalf("%d addresses tracked, limit %d", len(l.recent), maxSources)
	}
}

// TestSybilFloodKeepsTrustedDevice plays a Sybil flood on a chosen clock: an attacker
// announces hundreds of fresh identities (each a valid device) every second.
// From its own address only 16 of them a minute get in, so the table never
// fills; from many (spoofed) addresses it fills the table, but the trusted Mac
// (Options.Keep) is never evicted, comes back at once after a restart (bye,
// then newer announcements) and stays visible for the whole flood.
func TestSybilFloodKeepsTrustedDevice(t *testing.T) {
	logs := newLogSink(t)
	var keep keepSet
	s := keptService(t, newSelf(t, "ubuntu", 47475), &keep, logs)
	mac := newTestPeer(t, "MacBook Pro", 50001, "10.231.77.3")
	keep.add(mac.id)
	macSrc := ap("10.231.77.3:47474")
	t0 := time.Now()
	s.handleDatagram(mac.datagram(t, protocol.AnnounceHello, false), macSrc, t0)

	visible := func(now time.Time) bool {
		for _, p := range peersAt(s, now) {
			if p.Info.ID == mac.id {
				return true
			}
		}
		return false
	}
	// flood runs rounds of the attacker (every second, each identity from
	// srcOf(i)), the Mac announcing every 5 s and the expiry loop. In round
	// restartAt the Mac quits (bye); in the next round, after the attacker's
	// datagrams, it comes back with newer announcements. It returns the end time
	// and the table size right before the Mac came back.
	flood := func(start time.Time, rounds int, sybils []*testPeer, srcOf func(i int) string, restartAt int) (time.Time, int) {
		now, sizeAtReturn := start, 0
		for r := range rounds {
			now = start.Add(time.Duration(r) * time.Second)
			for i, p := range sybils {
				ip := srcOf(i)
				s.handleDatagram(p.datagram(t, protocol.AnnounceHello, false), ap(ip+":47474"), now)
			}
			switch {
			case r == restartAt:
				s.handleDatagram(mac.datagram(t, protocol.AnnounceBye, false), macSrc, now)
				if visible(now) {
					t.Fatal("the Mac's bye was ignored")
				}
				s.expire(now)
				continue
			case r == restartAt+1:
				sizeAtReturn = len(s.peers)
				s.handleDatagram(mac.datagram(t, protocol.AnnounceHello, true), macSrc, now)
			case r%5 == 0:
				s.handleDatagram(mac.datagram(t, protocol.AnnounceHello, false), macSrc, now)
			}
			s.expire(now)
			if !visible(now) {
				t.Fatalf("round %d: the trusted Mac is not visible (%d devices)", r, len(s.peers))
			}
		}
		return now, sizeAtReturn
	}

	// From the attacker's own address: 200 identities for a minute.
	own := make([]*testPeer, 200)
	for i := range own {
		own[i] = newTestPeer(t, fmt.Sprintf("Printer %d", i), 9100, "10.231.77.66")
	}
	now, _ := flood(t0.Add(time.Second), 60, own, func(int) string { return "10.231.77.66" }, 30)
	if n := len(s.peers); n > 1+newIDsPerSource {
		t.Fatalf("%d devices after a minute of flooding from one address", n)
	}
	// From 600 spoofed addresses (one identity each): the table fills up and stays
	// full (evicted identities come back in the next round).
	spoofed := make([]*testPeer, 600)
	for i := range spoofed {
		spoofed[i] = newTestPeer(t, fmt.Sprintf("Sybil %d", i), 9100, nthAddr(232, i))
	}
	_, size := flood(now.Add(time.Second), 10, spoofed, func(i int) string { return nthAddr(232, i) }, 5)
	if size != maxPeers {
		t.Fatalf("the table held %d devices when the Mac came back, want a full table (%d)", size, maxPeers)
	}
	if n := len(s.peers); n != maxPeers {
		t.Fatalf("%d devices, want a full table", n)
	}
}

// TestIDLikeNamesAreMarked: names that look like device IDs are shown as
// "Device <name>", whether announced, probed or learned; the rule is
// idempotent and keeps names within protocol.MaxDeviceNameRunes.
func TestIDLikeNamesAreMarked(t *testing.T) {
	victim := newTestKey(t).id
	short := strings.ToUpper(victim[:4] + "-" + victim[4:8])
	for name, want := range map[string]bool{
		"6178-89A9": true, "617889a9": true, "abcd-ef0123": true, " 6178-89a9 ": true, "DeadBeef": true,
		"12345678": true, victim: true, strings.ToUpper(victim): true, short: true,
		"6178-" + strings.Repeat("a", 64): true, "6178" + strings.Repeat("a", 64): true,
		"6178-" + strings.Repeat("a", 65): false, "6178": false, "6178-89A": false, "6178--89A9": false,
		"61-7889A9": false, "6178-89A9-": false, "ChimeraLink 6178-89A9": false, "Kitchen iMac": false,
		"６１７８-８９Ａ９": false, "6178 89A9": false, "g178-89A9": false, "": false, "Device 6178-89A9": false,
	} {
		if got := LooksLikeDeviceID(name); got != want {
			t.Errorf("LooksLikeDeviceID(%q) = %v, want %v", name, got, want)
		}
	}
	for name, want := range map[string]string{
		short:                   "Device " + short,
		" 6178-89a9 ":           "Device 6178-89a9",
		victim:                  "Device " + victim[:protocol.MaxDeviceNameRunes-len("Device ")],
		"Kitchen iMac":          "Kitchen iMac",
		"ChimeraLink " + short:  "ChimeraLink " + short,
		"Device " + short:       "Device " + short,
		"  deadbeef\u200b0000 ": "Device deadbeef0000",
	} {
		d, err := sanitizeDevice(devInfo(testID(1), name, 4000))
		if err != nil || d.Name != want {
			t.Errorf("sanitizeDevice(name %q) = %q, %v; want %q", name, d.Name, err, want)
			continue
		}
		if again, _ := sanitizeDevice(d); again != d {
			t.Errorf("not idempotent: %q -> %q", d.Name, again.Name)
		}
	}

	// A device announcing a trusted device's short ID as its name.
	s := tableService(t, newSelf(t, "ubuntu", 47475))
	evil := newTestPeer(t, short, 50666, "192.168.1.66")
	s.handleDatagram(evil.datagram(t, protocol.AnnounceHello, false), ap("192.168.1.66:47474"), time.Now())
	if p, ok := entry(s, evil.id); !ok || p.info.Name != "Device "+short {
		t.Fatalf("announced name shown as %q (ok=%v)", p.info.Name, ok)
	}
	// Learned (TLS-verified offer) names follow the same rule.
	s.Learn(devInfo(testID(0x42), strings.ToLower(short), 4000), "192.168.1.67")
	if p, ok := s.Lookup(testID(0x42)); !ok || p.Info.Name != "Device "+strings.ToLower(short) {
		t.Fatalf("learned name shown as %q (ok=%v)", p.Info.Name, ok)
	}
	// A sender announces its own ID-like name the way receivers show it.
	me := newSelf(t, short, 50341)
	sender := tableService(t, me)
	setAddrs(sender, "192.168.1.68")
	b, ok := sender.payload(protocol.AnnounceHello, false, "")
	if !ok {
		t.Fatal("no payload")
	}
	if d := checkSigned(t, b); d.dev.Name != "Device "+short {
		t.Fatalf("own ID-like name announced as %q", d.dev.Name)
	}
}

// TestOwnAddrs: the "addrs" of our datagrams are the IPv4 addresses of the
// interfaces we use (non-loopback first, deduplicated), loopback addresses only
// when we talk over loopback, at most maxOwnAddrs.
func TestOwnAddrs(t *testing.T) {
	up := net.FlagUp | net.FlagRunning
	lan := up | net.FlagBroadcast | net.FlagMulticast
	en0 := ifaceAddrs{ifi: net.Interface{Name: "en0", Flags: lan}, prefixes: []netip.Prefix{
		netip.MustParsePrefix("192.168.1.23/24"), netip.MustParsePrefix("10.0.0.5/24")}}
	en1 := ifaceAddrs{ifi: net.Interface{Name: "en1", Flags: lan}, prefixes: []netip.Prefix{
		netip.MustParsePrefix("192.168.1.23/24"), netip.MustParsePrefix("172.16.0.9/16")}}
	lo := ifaceAddrs{ifi: net.Interface{Name: "lo0", Flags: up | net.FlagLoopback}, prefixes: []netip.Prefix{
		netip.MustParsePrefix("127.0.0.1/8")}}
	for _, tc := range []struct {
		name     string
		list     []ifaceAddrs
		loopback bool
		want     []string
	}{
		{"loopback interface listed", []ifaceAddrs{lo, en0, en1}, true, []string{"192.168.1.23", "10.0.0.5", "172.16.0.9", "127.0.0.1"}},
		{"no loopback", []ifaceAddrs{en0, en1}, false, []string{"192.168.1.23", "10.0.0.5", "172.16.0.9"}},
		{"loopback without a loopback interface", []ifaceAddrs{en0}, true, []string{"192.168.1.23", "10.0.0.5", "127.0.0.1"}},
		{"nothing", nil, false, nil},
		{"only loopback", nil, true, []string{"127.0.0.1"}},
	} {
		if got := ownAddrs(tc.list, tc.loopback, netip.Addr{}); !slices.Equal(got, tc.want) {
			t.Errorf("%s: ownAddrs = %v, want %v", tc.name, got, tc.want)
		}
	}
	var many []netip.Prefix
	for i := range 40 {
		many = append(many, netip.MustParsePrefix(nthAddr(5, i)+"/24"))
	}
	got := ownAddrs([]ifaceAddrs{{ifi: net.Interface{Name: "br0", Flags: lan}, prefixes: many}, lo}, true, netip.Addr{})
	if len(got) != maxOwnAddrs || got[0] != "10.5.0.0" || got[len(got)-1] != "127.0.0.1" {
		t.Fatalf("40 addresses: %v", got)
	}
}

// TestAddressChangeIsPickedUp: a changed interface address is in "addrs" by the
// next announcement round, without waiting for the periodic re-check (receivers
// drop datagrams from addresses that are not listed); with no address at all
// nothing is announced.
func TestAddressChangeIsPickedUp(t *testing.T) {
	logs := newLogSink(t)
	self := newSelf(t, "Me", 50342)
	s := New(Options{Self: self.get, Signer: self.priv, NoMulticast: true, NoBroadcast: true, Logf: logs.logf})
	defer s.Close()
	s.defaultRoute = func() netip.Addr { return netip.Addr{} }
	lan := net.FlagUp | net.FlagRunning | net.FlagBroadcast | net.FlagMulticast
	var mu sync.Mutex
	cur := []ifaceAddrs{{ifi: net.Interface{Name: "en0", Flags: lan}, prefixes: []netip.Prefix{netip.MustParsePrefix("192.168.1.23/24")}}}
	s.listIfaces = func() []ifaceAddrs {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}
	set := func(prefixes ...string) {
		mu.Lock()
		defer mu.Unlock()
		cur = nil
		if len(prefixes) > 0 {
			ia := ifaceAddrs{ifi: net.Interface{Name: "en0", Flags: lan}}
			for _, p := range prefixes {
				ia.prefixes = append(ia.prefixes, netip.MustParsePrefix(p))
			}
			cur = []ifaceAddrs{ia}
		}
	}
	t0 := time.Now()
	s.rescan(t0)
	if got := s.addrs(); !slices.Equal(got, []string{"192.168.1.23"}) {
		t.Fatalf("addrs = %v", got)
	}
	set("192.168.1.77/24") // DHCP gave en0 another address
	s.maybeRescan(t0.Add(5 * time.Second))
	if got := s.addrs(); !slices.Equal(got, []string{"192.168.1.77"}) {
		t.Fatalf("addrs after an address change = %v", got)
	}
	s.maybeRescan(t0.Add(10 * time.Second)) // nothing changed, no re-check due
	if !s.lastRescan.Equal(t0.Add(5 * time.Second)) {
		t.Fatalf("re-checked without a change (last re-check %v)", s.lastRescan)
	}
	set() // cable unplugged
	s.maybeRescan(t0.Add(15 * time.Second))
	if b, ok := s.payload(protocol.AnnounceHello, false, ""); ok || len(s.addrs()) != 0 {
		t.Fatalf("announced without an address: %s", b)
	}
	if !strings.Contains(logs.String(), "not announcing: this device has no IPv4 address") {
		t.Errorf("not logged:\n%s", logs)
	}
}
