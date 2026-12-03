package discovery

// Tests of relayed and replayed datagrams against signed discovery (docs/SPEC.md
// §2.2): a solicited reply relayed to another receiver must not take a trusted
// device's first address or push its real address out, replays must not keep a
// sleeping device online, fresh-key byes must not evict a quitting device's bye
// mark, relayed copies alone must not change anything, and datagrams with unusual
// JSON are handled as they were verified. A benchmark measures what the cheapest
// datagrams an attacker can send cost the receiver.

import (
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"chimeralink/internal/protocol"
)

// solicitReply makes the real service v (listening on 127.0.0.1:vPort) answer a
// query announcement from an attacker's own, validly signed device, and returns
// v's unicast reply exactly as received.
func solicitReply(t *testing.T, attacker *testPeer, vPort int) []byte {
	t.Helper()
	c := listenLoopback(t)
	q := attacker.datagram(t, protocol.AnnounceHello, true)
	sendRaw(t, c, loopbackDst(vPort), q)
	buf := make([]byte, 8192)
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		n, _, err := c.ReadFromUDPAddrPort(buf)
		if err != nil {
			t.Fatalf("no reply from the victim device: %v", err)
		}
		d, derr := decodeAnnouncement(buf[:n])
		if derr == nil && d.typ == protocol.AnnounceReply {
			if d.to != attacker.id {
				t.Fatalf("the reply is addressed to %s, not to the device that asked", shortID(d.to))
			}
			return slices.Clone(buf[:n])
		}
	}
}

// TestRelayedSolicitedReplyChangesNothing: a LAN host asks the real
// device V for a unicast reply (a query announcement from its own key, which V
// answers), then relays that genuine reply to receiver R from its own source
// address, from three more (spoofed) addresses, and from V's own address. In v1
// the reply was newer than anything R saw from V, so R accepted it as V's newest
// datagram: the relayer's address came first and four relays pushed V's real
// address out of the list. Now the reply is addressed to the attacker (R is not
// its recipient) and lists only V's own addresses, so every relay is invalid and
// R's view of V never changes.
func TestRelayedSolicitedReplyChangesNothing(t *testing.T) {
	// V: a real service (the reply is produced by the product code) whose own
	// addresses are 192.168.1.10 and loopback (it talks to the attacker over
	// loopback in this test).
	vSelf := newSelf(t, "MacBook Pro", 50001)
	vPort := freeUDPPort(t)
	vOpts := loopbackOptions(vPort, vSelf, newLogSink(t))
	vOpts.Interval = time.Hour
	v := New(vOpts)
	v.listIfaces = func() []ifaceAddrs {
		return []ifaceAddrs{
			{ifi: net.Interface{Name: "en0", Flags: net.FlagUp | net.FlagRunning}, prefixes: []netip.Prefix{netip.MustParsePrefix("192.168.1.10/24")}},
			{ifi: net.Interface{Name: "lo0", Flags: net.FlagUp | net.FlagRunning | net.FlagLoopback}, prefixes: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/8")}},
		}
	}
	if err := v.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v.Close() })

	r := tableService(t, newSelf(t, "ubuntu", 47475))
	attacker := newTestPeer(t, "Printer", 9100)

	realSrc := ap("192.168.1.10:47474")
	realAddr := "192.168.1.10:50001"
	t0 := time.Now()

	// V's genuine periodic announcement reaches R.
	ann, ok := v.payload(protocol.AnnounceHello, false, "")
	if !ok {
		t.Fatal("no payload")
	}
	r.handleDatagram(ann, realSrc, t0)
	p, _ := entry(r, vSelf.id)
	t.Logf("after V's own announcement: addrs=%v", addrList(p))
	if !slices.Equal(addrList(p), []string{realAddr}) {
		t.Fatalf("V's own announcement: addrs=%v", addrList(p))
	}
	_, invalid0, _ := counters(r)

	// 2 s later (V announces every 5 s), the attacker solicits a reply and relays it
	// from its own address, three more (spoofed) ones, and V's own address.
	reply := solicitReply(t, attacker, vPort)
	relays := []string{"192.168.1.66:40000", "192.168.1.67:40000", "192.168.1.68:40000", "192.168.1.69:40000", "192.168.1.10:47474"}
	for i, src := range relays {
		r.handleDatagram(reply, ap(src), t0.Add(2*time.Second+time.Duration(i)*10*time.Millisecond))
	}
	p, _ = entry(r, vSelf.id)
	t.Logf("after relaying the solicited reply from %d addresses: addrs=%v info=%+v", len(relays), addrList(p), p.info)
	firstTaken := addrList(p)[0] != realAddr
	evicted := !slices.Contains(addrList(p), realAddr)

	// V's next own announcement, right after another relayed reply.
	reply2 := solicitReply(t, newTestPeer(t, "Printer 2", 9100), vPort)
	r.handleDatagram(reply2, ap("192.168.1.66:40000"), t0.Add(4500*time.Millisecond))
	ann2, _ := v.payload(protocol.AnnounceHello, false, "")
	r.handleDatagram(ann2, realSrc, t0.Add(5*time.Second))
	p, _ = entry(r, vSelf.id)
	t.Logf("V's next announcement right after another relay: addrs=%v", addrList(p))
	stillFirst := addrList(p)[0] != realAddr

	if firstTaken || evicted || stillFirst || !slices.Equal(addrList(p), []string{realAddr}) {
		t.Errorf("relayed solicited replies: attacker first=%v, real address evicted=%v, attacker still first after V's next announcement=%v (addrs %v)",
			firstTaken, evicted, stillFirst, addrList(p))
	}
	if _, invalid, _ := counters(r); invalid-invalid0 != uint64(len(relays)+1) {
		t.Errorf("%d of %d relayed replies counted as invalid", invalid-invalid0, len(relays)+1)
	}
}

// TestReplayedAnnouncementsDontKeepSleepingDeviceOnline: once a device's
// entry merely expired (laptop asleep, no bye), an attacker that recorded a
// series of its genuine multicast announcements replays them one by one. In v1
// the expired device's timestamp was forgotten, so the replay kept it "online"
// at the attacker's address for as long as the recording lasted. Now the replay
// is invalid from the attacker's address, and from the device's own (spoofed)
// address it is not newer than the remembered timestamp, for an hour.
func TestReplayedAnnouncementsDontKeepSleepingDeviceOnline(t *testing.T) {
	r := tableService(t, newSelf(t, "ubuntu", 47475))
	mac := newTestPeer(t, "MacBook Pro", 50001, "192.168.1.10")
	t0 := time.Now()
	// Recorded by the attacker while the Mac was awake: 60 announcements (5 min).
	var rec [][]byte
	for range 60 {
		rec = append(rec, mac.datagram(t, protocol.AnnounceHello, false))
	}
	// The Mac's last own announcement, then it sleeps (no bye).
	last := mac.datagram(t, protocol.AnnounceHello, false)
	r.handleDatagram(last, ap("192.168.1.10:47474"), t0)
	r.expire(t0.Add(25 * time.Second))
	if _, ok := entry(r, mac.id); ok {
		t.Fatal("entry did not expire")
	}
	online := 0
	now := t0.Add(26 * time.Second)
	for i, b := range rec {
		r.handleDatagram(b, ap("192.168.1.66:47474"), now)
		r.handleDatagram(b, ap("192.168.1.10:47474"), now.Add(time.Millisecond))
		now = now.Add(5 * time.Second)
		r.expire(now)
		if p, ok := entry(r, mac.id); ok && r.onlineLocked(&p, now) {
			online++
			if i == len(rec)-1 {
				t.Logf("after %v of replay: online at %v", now.Sub(t0.Add(26*time.Second)), addrList(p))
			}
		}
	}
	if online > 0 {
		t.Errorf("the sleeping Mac stayed online for %d of %d replay steps (%v)", online, len(rec), time.Duration(online)*5*time.Second)
	}
	if received, _, _ := counters(r); received != 1 {
		t.Errorf("%d datagrams accepted, want only the Mac's own", received)
	}
}

// TestByeFloodKeepsByeMark: a flood of genuine byes from fresh keys
// (each a valid device) evicted the bye mark of a real device that just quit, so
// a replay of its older announcement brought it back at once. Now byes of
// devices that are not in the table leave no mark at all.
func TestByeFloodKeepsByeMark(t *testing.T) {
	r := tableService(t, newSelf(t, "ubuntu", 47475))
	mac := newTestPeer(t, "MacBook Pro", 50001, "192.168.1.10")
	t0 := time.Now()
	ann := mac.datagram(t, protocol.AnnounceHello, false)
	r.handleDatagram(ann, ap("192.168.1.10:47474"), t0)
	r.handleDatagram(mac.datagram(t, protocol.AnnounceBye, false), ap("192.168.1.10:47474"), t0.Add(time.Second))
	if _, ok := entry(r, mac.id); ok {
		t.Fatal("bye ignored")
	}
	for i := range 600 {
		k := newTestPeer(t, "x", 1, "192.168.1.66")
		r.handleDatagram(k.datagram(t, protocol.AnnounceBye, false), ap("192.168.1.66:47474"), t0.Add(2*time.Second+time.Duration(i)*time.Microsecond))
	}
	for _, src := range []string{"192.168.1.66:47474", "192.168.1.10:47474"} {
		r.handleDatagram(ann, ap(src), t0.Add(3*time.Second))
		if p, ok := entry(r, mac.id); ok {
			t.Errorf("a replayed older announcement (from %s) brought the Mac back 2 s after its bye: addrs=%v", src, addrList(p))
		}
	}
	if n := r.gone.len(); n != 1 {
		t.Errorf("%d devices remembered, want 1 (the Mac)", n)
	}
}

// BenchmarkHandleDatagram measures the receiver's cost per datagram for the cheapest
// datagrams an attacker can send that still reach the signature check, and for
// datagrams dropped before it.
func BenchmarkHandleDatagram(b *testing.B) {
	self := newSelf(b, "ubuntu", 47475)
	s := New(Options{Self: self.get, Signer: self.priv, Loopback: true})
	defer s.Close()
	victim := newTestPeer(b, "MacBook Pro", 50001, "192.168.1.66")
	now := time.Now()
	s.handleDatagram(victim.datagram(b, protocol.AnnounceHello, false), ap("192.168.1.66:47474"), now)
	// A forged datagram: the victim's real key, a newer ts, an invalid signature.
	w := victim.wireOf(b, protocol.AnnounceHello, false, victim.nextTS()+1_000_000, "", victim.info)
	other := newTestKey(b)
	w.Sig = other.sign(b, protocol.AnnounceHello, false, w.TS, w.To, w.Addrs, w.Device)
	badSig := encodeWire(b, w)
	old := victim.datagramWith(b, protocol.AnnounceHello, false, 1, victim.info)
	relayed := victim.datagram(b, protocol.AnnounceHello, false)
	src := ap("192.168.1.66:47474")

	b.Run("forged-sig-known-key", func(b *testing.B) {
		for b.Loop() {
			s.handleDatagram(badSig, src, now)
		}
	})
	b.Run("older-ts-dropped-before-verify", func(b *testing.B) {
		for b.Loop() {
			s.handleDatagram(old, src, now)
		}
	})
	b.Run("relayed-dropped-before-verify", func(b *testing.B) {
		for b.Loop() {
			s.handleDatagram(relayed, ap("192.168.1.99:47474"), now)
		}
	})
	// Fresh keys: every datagram a new (valid) device; precomputed.
	fresh := make([][]byte, 4096)
	for i := range fresh {
		k := newTestPeer(b, "flood", 1, "192.168.1.66")
		w := k.wireOf(b, protocol.AnnounceHello, false, 1, "", k.info)
		w.Sig = other.sign(b, protocol.AnnounceHello, false, 1, w.To, w.Addrs, w.Device) // invalid: no table entry is made
		fresh[i] = encodeWire(b, w)
	}
	b.Run("fresh-key-forged-sig", func(b *testing.B) {
		i := 0
		for b.Loop() {
			s.handleDatagram(fresh[i%len(fresh)], src, now)
			i++
		}
	})
}

// TestOddJSONVerifiedAsUsed: datagrams whose JSON is unusual but whose signature covers exactly
// the device bytes are handled consistently: what is verified is what is used.
func TestOddJSONVerifiedAsUsed(t *testing.T) {
	r := tableService(t, newSelf(t, "ubuntu", 47475))
	dev := newTestPeer(t, "Mac", 50001, "192.168.1.10")
	key := dev.keyB64()
	addrs := []string{"192.168.1.10"}
	mk := func(devRaw string, ts int64, around string) []byte {
		sig := dev.sign(t, protocol.AnnounceHello, false, ts, "", addrs, []byte(devRaw))
		return []byte(`{"magic":"chimeralink","proto":1,"type":"announce","ts":` + itoa(ts) + `,"addrs":["192.168.1.10"],"key":"` + key + `","sig":"` + sig + `","device":` + around + devRaw + around + `}`)
	}
	info := dev.info
	spaced := `{ "id" : "` + info.ID + `", "name":"Mac 💻", "platform":"linux","version":"1","protocol":1,"port":50001,"receive":"everyone" }`
	now := time.Now()
	ts := dev.nextTS()
	r.handleDatagram(mk(spaced, ts, "  \n "), ap("192.168.1.10:47474"), now)
	p, ok := entry(r, dev.id)
	if !ok || p.info.Name != "Mac 💻" {
		t.Fatalf("spaced/escaped device JSON: ok=%v info=%+v", ok, p.info)
	}
	// Duplicate "device" keys: Go keeps the last one, and that is also what is verified.
	ts2 := dev.nextTS()
	first := `{"id":"` + info.ID + `","name":"First","platform":"linux","version":"1","protocol":1,"port":50001,"receive":"everyone"}`
	last := `{"id":"` + info.ID + `","name":"Last","platform":"linux","version":"1","protocol":1,"port":50001,"receive":"everyone"}`
	sigFirst := dev.sign(t, protocol.AnnounceHello, false, ts2, "", addrs, []byte(first))
	dup := []byte(`{"magic":"chimeralink","proto":1,"type":"announce","ts":` + itoa(ts2) + `,"addrs":["192.168.1.10"],"key":"` + key + `","sig":"` + sigFirst + `","device":` + first + `,"DEVICE":` + last + `}`)
	_, inv0, _ := counters(r)
	r.handleDatagram(dup, ap("192.168.1.10:47474"), now.Add(time.Second))
	p, _ = entry(r, dev.id)
	if _, inv, _ := counters(r); p.info.Name != "Mac 💻" || inv != inv0+1 {
		t.Fatalf("signature over the first of two device values was accepted: name=%q", p.info.Name)
	}
	// Duplicate "type" keys: the last one is used for both verifying and handling.
	ts3 := dev.nextTS()
	sigBye := dev.sign(t, protocol.AnnounceBye, false, ts3, "", addrs, []byte(last))
	typ := []byte(`{"magic":"chimeralink","proto":1,"type":"bye","TYPE":"announce","ts":` + itoa(ts3) + `,"addrs":["192.168.1.10"],"key":"` + key + `","sig":"` + sigBye + `","device":` + last + `}`)
	r.handleDatagram(typ, ap("192.168.1.10:47474"), now.Add(2*time.Second))
	if p, ok := entry(r, dev.id); !ok || p.info.Name == "Last" {
		t.Fatalf("a bye signature was accepted as an announcement (ok=%v, name %q)", ok, p.info.Name)
	}
	// Duplicate "addrs" keys: the signature covers the first list, the last one
	// (the relayer's address) is used, so it does not verify.
	ts4 := dev.nextTS()
	sig4 := dev.sign(t, protocol.AnnounceHello, false, ts4, "", addrs, []byte(last))
	addrDup := []byte(`{"magic":"chimeralink","proto":1,"type":"announce","ts":` + itoa(ts4) + `,"addrs":["192.168.1.10"],"ADDRS":["192.168.1.66"],"key":"` + key + `","sig":"` + sig4 + `","device":` + last + `}`)
	_, inv0, _ = counters(r)
	r.handleDatagram(addrDup, ap("192.168.1.66:47474"), now.Add(3*time.Second))
	if _, inv, _ := counters(r); inv != inv0+1 {
		t.Fatal("a datagram with a second addrs list was not invalid")
	}
	if p, _ := entry(r, dev.id); slices.ContainsFunc(addrList(p), func(a string) bool { return strings.HasPrefix(a, "192.168.1.66:") }) {
		t.Fatalf("the second addrs list was used: %v", addrList(p))
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// TestRelayedCopiesCannotEvict: relaying copies of the device's own announcement
// (no fresh timestamp) from four other addresses never changes its address list:
// they are not the device's addresses, so they are invalid.
func TestRelayedCopiesCannotEvict(t *testing.T) {
	r := tableService(t, newSelf(t, "ubuntu", 47475))
	mac := newTestPeer(t, "MacBook Pro", 50001, "192.168.1.10")
	t0 := time.Now()
	for round := 0; round < 3; round++ {
		at := t0.Add(time.Duration(round) * 5 * time.Second)
		b := mac.datagram(t, protocol.AnnounceHello, false)
		r.handleDatagram(b, ap("192.168.1.10:47474"), at)
		for i, src := range []string{"192.168.1.66:1", "192.168.1.67:1", "192.168.1.68:1", "192.168.1.69:1"} {
			r.handleDatagram(b, ap(src), at.Add(time.Duration(i+1)*100*time.Millisecond))
		}
		p, _ := entry(r, mac.id)
		if got := addrList(p); !slices.Equal(got, []string{"192.168.1.10:50001"}) {
			t.Fatalf("round %d: addrs=%v", round, got)
		}
		t.Logf("round %d: addrs=%v", round, addrList(p))
	}
}
