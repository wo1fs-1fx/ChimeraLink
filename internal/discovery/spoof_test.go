package discovery

// Tests that datagrams an attacker without a device's key can send change nothing
// about the device (signed discovery, docs/SPEC.md §2.2): one spoofed announcement
// must not mark it "not receiving" or replace its preferred address, spoofed
// announcements must not put the attacker's address first, and spoofed byes or
// renames must not remove a trusted device so that a lookalike is the only device
// with its name. Each attack is tried with every such datagram.

import (
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"chimeralink/internal/protocol"
)

// peersAt returns the peers online at now (like Peers, on a chosen clock).
func peersAt(s *Service, now time.Time) []Peer {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Peer
	for _, p := range s.peers {
		if s.onlineLocked(p, now) {
			out = append(out, s.exportLocked(p, now))
		}
	}
	slices.SortFunc(out, comparePeers)
	return out
}

// named returns the IDs of the peers called name.
func named(ps []Peer, name string) []string {
	var ids []string
	for _, p := range ps {
		if p.Info.Name == name {
			ids = append(ids, p.Info.ID)
		}
	}
	return ids
}

// forgeries returns the datagrams an attacker holding only its own key can send
// from its address src (an IP) to make victim look like info (typ: announce or
// bye): unsigned (what worked before signed discovery), signed with the
// attacker's key, and carrying the victim's key with the attacker's signature.
// They list src as the sender's address, so the receiver's source check passes,
// and their timestamps lie a year ahead, so they are always newer than anything
// accepted and reach the signature check (and, were one accepted, it would shut
// the real device out).
func forgeries(t testing.TB, attacker testKey, victim *testPeer, src string, typ protocol.AnnounceType, info protocol.DeviceInfo) [][]byte {
	t.Helper()
	devJSON := mustJSON(t, info)
	ts := time.Now().AddDate(1, 0, 0).UnixMilli()
	addrs := []string{src}
	own := attacker.wire(t, typ, false, ts, "", addrs, devJSON)
	stolenKey := attacker.wire(t, typ, false, ts, "", addrs, devJSON)
	stolenKey.Key = victim.keyB64()
	return [][]byte{unsignedDatagram(t, typ, false, info), encodeWire(t, own), encodeWire(t, stolenKey)}
}

// TestSpoofedAnnouncementChangesNothing: datagrams claiming a known device's ID with
// receive "off" and the attacker's port change neither its info nor its addresses.
// Before signed discovery the first (unsigned) one did.
func TestSpoofedAnnouncementChangesNothing(t *testing.T) {
	logs := newLogSink(t)
	port := freeUDPPort(t)
	s := startService(t, loopbackOptions(port, newSelf(t, "Me", 47474), logs))
	real := listenLoopback(t)
	victim := newTestPeer(t, "Morgan's Linux", 47474)
	sendRaw(t, real, loopbackDst(port), victim.datagram(t, protocol.AnnounceHello, false))
	waitFor(t, 2*time.Second, "victim known", func() bool { _, ok := s.Lookup(victim.id); return ok })
	before, _ := s.Lookup(victim.id)

	attacker := listenLoopback(t)
	spoof := victim.info
	spoof.Name, spoof.Receive, spoof.Port = "Morgan's Linux", protocol.ReceiveOff, 6666
	time.Sleep(1100 * time.Millisecond) // past the sticky window
	invalid0 := s.Stats().Invalid
	attempts := forgeries(t, newTestKey(t), victim, "127.0.0.1", protocol.AnnounceHello, spoof)
	for _, b := range attempts {
		sendRaw(t, attacker, loopbackDst(port), b)
	}
	waitFor(t, 2*time.Second, "spoofs processed", func() bool {
		return s.Stats().Invalid == invalid0+uint64(len(attempts))
	})
	after, ok := s.Lookup(victim.id)
	if !ok || after.Info != before.Info || !slices.Equal(after.Addrs, before.Addrs) {
		t.Fatalf("spoofed announcement changed the device: before %+v %v, after %+v %v", before.Info, before.Addrs, after.Info, after.Addrs)
	}
	if after.Info.Receive != protocol.ReceiveEveryone || !slices.Equal(after.Addrs, []string{"127.0.0.1:47474"}) {
		t.Fatalf("after spoofing: receive=%s addrs=%v", after.Info.Receive, after.Addrs)
	}
}

// TestLookalikeAttackOnAChosenClock: an attacker that announces its own device under
// the real Mac's name tries to take the Mac's address, to remove it (announce and bye
// for its ID) and to rename it, so that its lookalike is the only device with that
// name; on a chosen clock with distinct source addresses: real Mac 192.168.1.3
// announcing every 5 s, attacker 192.168.1.2 sending every 20 ms.
func TestLookalikeAttackOnAChosenClock(t *testing.T) {
	const name = "MacBook Pro"
	const realAddr, evilIP = "192.168.1.3:50001", "192.168.1.2"
	const evilPort = 50666
	realMac := newTestPeer(t, name, 50001, "192.168.1.3")
	evil := newTestPeer(t, name, evilPort, evilIP) // the attacker's own, genuine identity
	evilSrc := netip.MustParseAddrPort(evilIP + ":47474")

	// run simulates d of traffic from t0: the real Mac announces every 5 s (its
	// latest datagram is passed to attack), attack runs every 20 ms, the expiry
	// loop every 250 ms, and check samples the table every 50 ms.
	run := func(s *Service, t0 time.Time, d time.Duration, attack func(now time.Time, latest []byte), check func(now time.Time)) {
		var latest []byte
		nextAnnounce := t0
		for at := time.Duration(0); at < d; at += 10 * time.Millisecond {
			now := t0.Add(at)
			if !now.Before(nextAnnounce) {
				latest = realMac.datagram(t, protocol.AnnounceHello, false)
				s.handleDatagram(latest, netip.MustParseAddrPort(realAddr), now)
				nextAnnounce = now.Add(5 * time.Second)
			}
			if at%(20*time.Millisecond) == 0 {
				attack(now, latest)
			}
			if at%(250*time.Millisecond) == 0 {
				s.expire(now)
			}
			if at%(50*time.Millisecond) == 0 {
				check(now)
			}
		}
	}

	t.Run("attacker announces the real ID with its own address", func(t *testing.T) {
		s := tableService(t, newSelf(t, "ubuntu", 47474))
		spoof := realMac.info
		spoof.Port = evilPort
		forged := forgeries(t, newTestKey(t), realMac, evilIP, protocol.AnnounceHello, spoof)
		samples := 0
		run(s, time.Now(), 12*time.Second, func(now time.Time, latest []byte) {
			for _, b := range forged {
				s.handleDatagram(b, evilSrc, now)
			}
			// The genuine datagram relayed from the attacker's address (all it can
			// do with the real key's signatures): not one of the Mac's own
			// addresses, so it is invalid.
			s.handleDatagram(latest, evilSrc, now)
		}, func(now time.Time) {
			samples++
			p, ok := entry(s, realMac.id)
			addrs := addrList(p)
			if !ok || p.info != realMac.info || !slices.Equal(addrs, []string{realAddr}) {
				t.Fatalf("real Mac at %v: %+v addrs %v (ok=%v)", now, p.info, addrs, ok)
			}
		})
		if samples < 200 {
			t.Fatalf("only %d samples", samples)
		}
		if _, _, ignored := counters(s); ignored != 0 {
			t.Fatalf("%d relayed or forged datagrams got past the source and signature checks", ignored)
		}
	})

	t.Run("announce and bye for the real ID from the attacker's address", func(t *testing.T) {
		s := tableService(t, newSelf(t, "ubuntu", 47474))
		oldBye := realMac.datagram(t, protocol.AnnounceBye, false) // captured in an earlier session
		forgedAnn := forgeries(t, newTestKey(t), realMac, evilIP, protocol.AnnounceHello, realMac.info)
		forgedBye := forgeries(t, newTestKey(t), realMac, evilIP, protocol.AnnounceBye, realMac.info)
		samples, onlyEvil, missing := 0, 0, 0
		run(s, time.Now(), 12*time.Second, func(now time.Time, latest []byte) {
			s.handleDatagram(evil.datagram(t, protocol.AnnounceHello, false), evilSrc, now)
			for _, b := range slices.Concat(forgedAnn, forgedBye, [][]byte{latest, oldBye}) {
				s.handleDatagram(b, evilSrc, now)
			}
		}, func(now time.Time) {
			samples++
			ids := named(peersAt(s, now), name)
			if len(ids) == 1 && ids[0] == evil.id {
				onlyEvil++
			}
			if !slices.Contains(ids, realMac.id) {
				missing++
			}
		})
		if onlyEvil != 0 || missing != 0 {
			t.Fatalf("attacker was the only %q in %d of %d samples; the real Mac was missing in %d", name, onlyEvil, samples, missing)
		}
	})

	t.Run("rename the real ID", func(t *testing.T) {
		s := tableService(t, newSelf(t, "ubuntu", 47474))
		renamed := realMac.info
		renamed.Name = "Old iMac"
		forged := forgeries(t, newTestKey(t), realMac, evilIP, protocol.AnnounceHello, renamed)
		samples, onlyEvil := 0, 0
		run(s, time.Now(), 12*time.Second, func(now time.Time, latest []byte) {
			s.handleDatagram(evil.datagram(t, protocol.AnnounceHello, false), evilSrc, now)
			for _, b := range forged {
				s.handleDatagram(b, evilSrc, now)
			}
		}, func(now time.Time) {
			samples++
			if ids := named(peersAt(s, now), name); len(ids) == 1 && ids[0] == evil.id {
				onlyEvil++
			}
		})
		if onlyEvil != 0 {
			t.Fatalf("attacker was the only %q in %d of %d samples", name, onlyEvil, samples)
		}
	})
}

// TestLookalikeAttackOverSockets is the same attack over real sockets where distinct
// loopback source addresses exist (Linux: victim 127.0.0.1, real Mac 127.0.0.3,
// attacker 127.0.0.2; the attacker never forges its source address).
func TestLookalikeAttackOverSockets(t *testing.T) {
	const name = "MacBook Pro"
	listen := func(ip string) *net.UDPConn {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(ip)})
		if err != nil {
			t.Skipf("no distinct loopback address %s here: %v", ip, err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	cReal, cEvil := listen("127.0.0.3"), listen("127.0.0.2")
	logs := newLogSink(t)
	port := freeUDPPort(t)
	opts := loopbackOptions(port, newSelf(t, "ubuntu", 47474), logs)
	opts.Interval = time.Hour
	s := startService(t, opts)
	dst := loopbackDst(port)

	realMac := newTestPeer(t, name, 50001, "127.0.0.3")
	evil := newTestPeer(t, name, 50666, "127.0.0.2")
	spoof := realMac.info
	spoof.Port = 50666
	renamed := realMac.info
	renamed.Name = "Old iMac"
	forged := slices.Concat(
		forgeries(t, newTestKey(t), realMac, "127.0.0.2", protocol.AnnounceHello, spoof),
		forgeries(t, newTestKey(t), realMac, "127.0.0.2", protocol.AnnounceHello, renamed),
		forgeries(t, newTestKey(t), realMac, "127.0.0.2", protocol.AnnounceBye, realMac.info),
	)
	// Signed in advance: the sending goroutine must not call t.Fatal.
	realDatagrams, evilDatagrams := make([][]byte, 80), make([][]byte, 80)
	for i := range realDatagrams {
		realDatagrams[i] = realMac.datagram(t, protocol.AnnounceHello, false)
		evilDatagrams[i] = evil.datagram(t, protocol.AnnounceHello, false)
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() { // the real Mac every 100 ms, relayed by the attacker right after
		defer close(done)
		for i := 0; ; i++ {
			b := realDatagrams[min(i, len(realDatagrams)-1)]
			_, _ = cReal.WriteToUDPAddrPort(b, dst)
			time.Sleep(5 * time.Millisecond)
			_, _ = cEvil.WriteToUDPAddrPort(b, dst)
			_, _ = cEvil.WriteToUDPAddrPort(evilDatagrams[min(i, len(evilDatagrams)-1)], dst)
			for range 10 {
				for _, f := range forged {
					_, _ = cEvil.WriteToUDPAddrPort(f, dst)
				}
				select {
				case <-stop:
					return
				case <-time.After(10 * time.Millisecond):
				}
			}
		}
	}()
	defer func() { close(stop); <-done }()

	realAddr := "127.0.0.3:50001"
	waitFor(t, 2*time.Second, "both devices", func() bool { return len(named(s.Peers(), name)) == 2 })
	samples := 0
	for end := time.Now().Add(1500 * time.Millisecond); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		samples++
		ps := s.Peers()
		if ids := named(ps, name); len(ids) != 2 {
			t.Fatalf("devices called %q: %v", name, ids)
		}
		// The attacker relays every genuine datagram of the real Mac 5 ms after it:
		// its address never becomes one of the Mac's.
		p, ok := s.Lookup(realMac.id)
		if !ok || p.Info != realMac.info || !slices.Equal(p.Addrs, []string{realAddr}) {
			t.Fatalf("real Mac: %+v addrs %v", p.Info, p.Addrs)
		}
	}
	st := s.Stats()
	t.Logf("%d samples; stats %+v", samples, st)
	if st.Invalid == 0 {
		t.Fatal("no forged datagram was rejected")
	}
}
