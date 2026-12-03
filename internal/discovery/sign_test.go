package discovery

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"chimeralink/internal/identity"
	"chimeralink/internal/protocol"
)

// entry returns a copy of the table entry of id, independent of the wall clock
// (tests that feed handleDatagram with chosen times look at the table directly).
func entry(s *Service, id string) (peerEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.peers[id]
	if p == nil {
		return peerEntry{}, false
	}
	c := *p
	c.addrs = slices.Clone(p.addrs)
	return c, true
}

// addrList returns the addresses of a table entry, preferred first.
func addrList(p peerEntry) []string {
	out := make([]string, len(p.addrs))
	for i, a := range p.addrs {
		out[i] = a.addr
	}
	return out
}

// counters returns received, invalid and ignored datagram counts.
func counters(s *Service) (received, invalid, ignored uint64) {
	return s.received.Load(), s.invalid.Load(), s.ignored.Load()
}

func ap(s string) netip.AddrPort { return netip.MustParseAddrPort(s) }

// TestStartRequiresMatchingSigner: Start refuses to run without a signing key, with
// a key receivers would not accept, or with a key that is not Self().ID's.
func TestStartRequiresMatchingSigner(t *testing.T) {
	logs := newLogSink(t)
	self := newSelf(t, "Me", 50300)
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		signer crypto.Signer
		want   string
	}{
		{"nil", nil, "Options.Signer"},
		{"P-384", p384, "ECDSA P-256"},
		{"Ed25519", edKey, "ECDSA P-256"},
		{"another device's key", newTestKey(t).priv, "not this device's identity key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := loopbackOptions(freeUDPPort(t), self, logs)
			opts.Signer = tc.signer
			s := New(opts)
			defer s.Close()
			err := s.Start(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Start = %v, want an error mentioning %q", err, tc.want)
			}
			if s.Stats().UDPPort != 0 {
				t.Fatal("a socket was opened")
			}
		})
	}

	// The key must also match the ID Self reports.
	s := New(loopbackOptions(freeUDPPort(t), self, logs))
	defer s.Close()
	wrongID := self.get()
	wrongID.ID = testID(0x77)
	s.opts.Self = func() protocol.DeviceInfo { return wrongID }
	if err := s.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "not this device's identity key") {
		t.Fatalf("Start with a foreign Self().ID = %v", err)
	}
}

// TestStartWithRealIdentity: the key and ID of identity.LoadOrCreate fit together
// (this is how the app wires Options.Signer), and other devices accept what the
// service sends.
func TestStartWithRealIdentity(t *testing.T) {
	id, err := identity.LoadOrCreate(filepath.Join(t.TempDir(), "id"))
	if err != nil {
		t.Fatal(err)
	}
	signer, ok := id.Certificate.PrivateKey.(crypto.Signer)
	if !ok {
		t.Fatalf("identity key is %T", id.Certificate.PrivateKey)
	}
	logs := newLogSink(t)
	c := listenLoopback(t)
	info := devInfo(id.ID, "Real Identity", 50301)
	opts := Options{
		Port: freeUDPPort(t), Self: func() protocol.DeviceInfo { return info }, Signer: signer,
		Logf: logs.logf, Loopback: true, NoMulticast: true, NoBroadcast: true, NoAutoScan: true,
		Interval: time.Hour, ExtraTargets: []string{c.LocalAddr().String()},
	}
	startService(t, opts)
	a, _, ok := readAnnouncement(t, c, time.Second) // checks the signature
	if !ok || !a.Query || a.Device.ID != id.ID || a.To != "" || !slices.Contains(a.Addrs, "127.0.0.1") {
		t.Fatalf("startup query = %+v (ok=%v)", a, ok)
	}
	der, err := base64.StdEncoding.DecodeString(a.Key)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(der, id.Certificate.Leaf.RawSubjectPublicKeyInfo) {
		t.Error("announced key differs from the certificate's SubjectPublicKeyInfo")
	}
}

// TestSentDatagramsAreSigned: announcements, replies and the bye are signed, carry
// the device's key, its addresses and strictly increasing timestamps; the copies
// of one round share a timestamp, and a reply names the device it answers.
func TestSentDatagramsAreSigned(t *testing.T) {
	logs := newLogSink(t)
	c1, c2 := listenLoopback(t), listenLoopback(t)
	self := newSelf(t, "Signer", 50302)
	port := freeUDPPort(t)
	opts := loopbackOptions(port, self, logs, c1.LocalAddr().String(), c2.LocalAddr().String())
	opts.Interval = time.Hour
	s := startService(t, opts)

	// read returns the next datagram on c, checked to be signed by self.
	read := func(c *net.UDPConn, what string) protocol.Announcement {
		t.Helper()
		a, _, ok := readAnnouncement(t, c, time.Second)
		if !ok {
			t.Fatalf("%s: nothing received", what)
		}
		if a.Key != self.keyB64() || a.Device != self.get() || !slices.Equal(a.Addrs, s.addrs()) || !slices.Contains(a.Addrs, "127.0.0.1") {
			t.Fatalf("%s: key %q device %+v addrs %v", what, a.Key, a.Device, a.Addrs)
		}
		return a
	}

	q1, q2 := read(c1, "startup query 1"), read(c2, "startup query 2")
	if !q1.Query || q1.TS != q2.TS || q1.Sig != q2.Sig || q1.To != "" {
		t.Fatalf("copies of the startup query differ: %+v / %+v", q1, q2)
	}
	s.AnnounceNow()
	a1, a2 := read(c1, "announcement 1"), read(c2, "announcement 2")
	if a1.Query || a1.TS != a2.TS || a1.TS <= q1.TS || a1.To != "" {
		t.Fatalf("announcement ts %d/%d after query ts %d", a1.TS, a2.TS, q1.TS)
	}

	// A query from a peer is answered with a signed reply addressed to it.
	peer := newTestPeer(t, "Asker", 50303)
	sendRaw(t, c1, loopbackDst(port), peer.datagram(t, protocol.AnnounceHello, true))
	r := read(c1, "reply")
	if r.Type != protocol.AnnounceReply || r.TS <= a1.TS || r.To != peer.id {
		t.Fatalf("reply %+v after ts %d", r, a1.TS)
	}

	_ = s.Close()
	b := read(c1, "bye")
	if b.Type != protocol.AnnounceBye || b.TS <= r.TS || b.To != "" {
		t.Fatalf("bye %+v after ts %d", b, r.TS)
	}
}

// TestSignedFormatMatchesSpec checks the wire format against the text of
// docs/SPEC.md §2.2 (discovery v2) with code independent of the package's own
// helpers: a datagram the service sends verifies by the letter of the spec, and
// one built by the letter of the spec is accepted.
func TestSignedFormatMatchesSpec(t *testing.T) {
	logs := newLogSink(t)
	c := listenLoopback(t)
	self := newSelf(t, `Spec <&> "Check" \ é 🎉`, 50304)
	port := freeUDPPort(t)
	opts := loopbackOptions(port, self, logs, c.LocalAddr().String())
	opts.Interval = time.Hour
	s := startService(t, opts)

	buf := make([]byte, 8192)
	_ = c.SetReadDeadline(time.Now().Add(time.Second))
	n, _, err := c.ReadFromUDPAddrPort(buf)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(buf[:n], &fields); err != nil {
		t.Fatal(err)
	}
	var typ, to, keyB64, sigB64 string
	var ts int64
	var query bool
	var addrs []string
	for name, dst := range map[string]any{"type": &typ, "key": &keyB64, "sig": &sigB64, "ts": &ts, "query": &query, "to": &to, "addrs": &addrs} {
		if raw, ok := fields[name]; ok {
			if err := json.Unmarshal(raw, dst); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		} else if name != "query" && name != "to" {
			t.Fatalf("field %q missing in %s", name, buf[:n])
		}
	}
	if _, ok := fields["to"]; ok {
		t.Errorf("an announcement carries \"to\": %s", fields["to"])
	}
	q := "0"
	if query {
		q = "1"
	}
	msg := "chimeralink-announce-v2\n" + typ + "\n" + q + "\n" + strconv.FormatInt(ts, 10) + "\n" + to + "\n" +
		strings.Join(addrs, ",") + "\n" + string(fields["device"])
	der, err := base64.StdEncoding.Strict().DecodeString(keyB64)
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(der); hex.EncodeToString(sum[:]) != self.id {
		t.Fatal("hex(SHA-256(key)) is not the device ID")
	}
	pubAny, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		t.Fatal(err)
	}
	pub, ok := pubAny.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		t.Fatalf("key is %T", pubAny)
	}
	sig, err := base64.StdEncoding.Strict().DecodeString(sigB64)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(msg))
	if !ecdsa.VerifyASN1(pub, digest[:], sig) {
		t.Fatalf("signature does not verify over %q", msg)
	}
	if want, _ := json.Marshal(self.get()); string(fields["device"]) != string(want) {
		t.Errorf("device value %s, want %s", fields["device"], want)
	}
	if typ != string(protocol.AnnounceHello) || !query || ts <= 0 {
		t.Errorf("type %q query %v ts %d", typ, query, ts)
	}
	if len(addrs) < 1 || len(addrs) > 32 || !slices.Contains(addrs, "127.0.0.1") {
		t.Errorf("addrs %v", addrs)
	}
	for _, a := range addrs {
		if ip, err := netip.ParseAddr(a); err != nil || !ip.Is4() || ip.String() != a {
			t.Errorf("address %q is not a dotted IPv4 address", a)
		}
	}

	// The other direction: a reply to the service written by hand, with
	// insignificant whitespace inside the device value (signed as transmitted)
	// and the fields in another order.
	peer := newTestKey(t)
	devJSON := `{ "id": "` + peer.id + `", "name": "Hand Made", "platform": "linux", "version": "9", "protocol": 1, "port": 50305, "receive": "off" }`
	ts = time.Now().UnixMilli()
	msg = "chimeralink-announce-v2\nreply\n0\n" + strconv.FormatInt(ts, 10) + "\n" + self.id + "\n10.20.30.40,127.0.0.1\n" + devJSON
	digest = sha256.Sum256([]byte(msg))
	sig, err = ecdsa.SignASN1(rand.Reader, peer.priv, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	datagram := `{"device": ` + devJSON + `, "sig": "` + base64.StdEncoding.EncodeToString(sig) +
		`", "addrs": ["10.20.30.40", "127.0.0.1"], "key": "` + base64.StdEncoding.EncodeToString(peer.der) +
		`", "to": "` + self.id + `", "ts": ` + strconv.FormatInt(ts, 10) + `, "type": "reply", "proto": 1, "magic": "chimeralink"}`
	sendRaw(t, c, loopbackDst(port), []byte(datagram))
	waitFor(t, time.Second, "hand-made datagram accepted", func() bool {
		p, ok := s.Lookup(peer.id)
		return ok && p.Info.Name == "Hand Made" && p.Info.Receive == protocol.ReceiveOff && slices.Equal(p.Addrs, []string{"127.0.0.1:50305"})
	})
}

// TestWireStructMatchesProtocol: wireAnnouncement (used to keep the device bytes)
// encodes exactly like protocol.Announcement.
func TestWireStructMatchesProtocol(t *testing.T) {
	dev := devInfo(testID(9), "Same <&>", 4000)
	for _, to := range []string{"", testID(10)} {
		addrs := []string{"192.168.1.5", "10.0.0.7"}
		a := protocol.Announcement{Magic: protocol.AnnounceMagic, Proto: 1, Type: protocol.AnnounceReply, Query: true, TS: 1234, To: to, Addrs: addrs, Key: "a2V5", Sig: "c2ln", Device: dev}
		w := wireAnnouncement{Magic: protocol.AnnounceMagic, Proto: 1, Type: protocol.AnnounceReply, Query: true, TS: 1234, To: to, Addrs: addrs, Key: "a2V5", Sig: "c2ln", Device: mustJSON(t, dev)}
		if got, want := string(mustJSON(t, w)), string(mustJSON(t, a)); got != want {
			t.Fatalf("wireAnnouncement encodes as\n%s\nprotocol.Announcement as\n%s", got, want)
		}
	}
}

// TestNextTSStrictlyIncreasing: timestamps grow with every call, also when the
// clock stands still or goes backwards.
func TestNextTSStrictlyIncreasing(t *testing.T) {
	now := time.Now()
	a := nextTS(now)
	b := nextTS(now)
	c := nextTS(now.Add(-time.Hour))
	d := nextTS(now.Add(time.Hour))
	if !(a < b && b < c && c < d) || d != now.Add(time.Hour).UnixMilli() {
		t.Fatalf("timestamps %d %d %d %d", a, b, c, d)
	}
}

// TestUnsignedAndForgedDatagramsChangeNothing: a known device's entry is not
// touched by unsigned datagrams, datagrams whose key is not the one of the device
// ID, datagrams whose signed bytes were changed, the device's genuine datagrams
// relayed from another address, and replies it sent to another device.
func TestUnsignedAndForgedDatagramsChangeNothing(t *testing.T) {
	s := tableService(t, newSelf(t, "Me", 50310))
	victim := newTestPeer(t, "Morgan's Linux", 47474, "192.168.1.10")
	attacker := newTestKey(t)
	evil := []string{"192.168.1.66"}
	t0 := time.Now()
	s.handleDatagram(victim.datagram(t, protocol.AnnounceHello, false), ap("192.168.1.10:47474"), t0)
	before, ok := entry(s, victim.id)
	if !ok {
		t.Fatal("victim not recorded")
	}

	spoof := victim.info
	spoof.Receive, spoof.Port, spoof.Name = protocol.ReceiveOff, 6666, "Morgan's Linux"
	spoofJSON := mustJSON(t, spoof)
	genuine := victim.wireOf(t, protocol.AnnounceHello, false, victim.nextTS(), "", victim.info)
	// The genuine datagram claiming the relayer's address too (not what was signed).
	evilAddrs := genuine
	evilAddrs.Addrs = []string{"192.168.1.10", "192.168.1.66"}
	attempts := []struct {
		name string
		b    []byte
		src  string
	}{
		{"unsigned", unsignedDatagram(t, protocol.AnnounceHello, false, spoof), ""},
		{"attacker's key claiming the victim's ID", encodeWire(t, attacker.wire(t, protocol.AnnounceHello, false, victim.nextTS(), "", evil, spoofJSON)), ""},
		{"victim's key, attacker's signature", encodeWire(t, func() wireAnnouncement {
			w := attacker.wire(t, protocol.AnnounceHello, false, victim.nextTS(), "", evil, spoofJSON)
			w.Key = victim.keyB64()
			return w
		}()), ""},
		{"tampered device bytes", encodeWire(t, func() wireAnnouncement {
			w := evilAddrs
			w.Device = spoofJSON
			return w
		}()), ""},
		{"one byte of the name changed", []byte(strings.Replace(string(encodeWire(t, evilAddrs)), "Morgan's", "Morgan`s", 1)), ""},
		{"tampered receive mode", []byte(strings.Replace(string(encodeWire(t, evilAddrs)), `"receive":"everyone"`, `"receive":"off"`, 1)), ""},
		{"far-future ts, victim's key, attacker's signature", encodeWire(t, func() wireAnnouncement {
			w := attacker.wire(t, protocol.AnnounceHello, false, time.Now().AddDate(10, 0, 0).UnixMilli(), "", evil, spoofJSON)
			w.Key = victim.keyB64()
			return w
		}()), ""},
		{"bye with the attacker's key", encodeWire(t, attacker.wire(t, protocol.AnnounceBye, false, victim.nextTS(), "", evil, mustJSON(t, victim.info))), ""},
		{"unsigned bye", unsignedDatagram(t, protocol.AnnounceBye, false, victim.info), ""},
		{"the genuine datagram relayed", encodeWire(t, genuine), ""},
		{"the genuine datagram with the relayer's address added", encodeWire(t, evilAddrs), ""},
		{"a genuine newer bye relayed", victim.datagram(t, protocol.AnnounceBye, false), ""},
		{"a genuine reply to another device, relayed", victim.reply(t, attacker.id), ""},
		{"a genuine reply to another device, spoofing the victim's address", victim.reply(t, attacker.id), "192.168.1.10:47474"},
	}
	_, invalid0, _ := counters(s)
	at := t0
	for _, a := range attempts {
		at = at.Add(1500 * time.Millisecond) // past stickyWindow: a forged address would come first
		src := a.src
		if src == "" {
			src = "192.168.1.66:50000"
		}
		s.handleDatagram(a.b, ap(src), at)
		after, ok := entry(s, victim.id)
		if !ok {
			t.Fatalf("%s: removed the victim", a.name)
		}
		if after.info != before.info || !slices.Equal(addrList(after), addrList(before)) || after.udpTS != before.udpTS || !after.udpSeen.Equal(before.udpSeen) {
			t.Fatalf("%s: changed the victim: %+v %v -> %+v %v", a.name, before.info, addrList(before), after.info, addrList(after))
		}
	}
	if _, invalid, _ := counters(s); invalid-invalid0 != uint64(len(attempts)) {
		t.Fatalf("%d of %d forged datagrams counted as invalid", invalid-invalid0, len(attempts))
	}
	// The untouched genuine datagram is still accepted afterwards, from the
	// victim's own address.
	s.handleDatagram(encodeWire(t, genuine), ap("192.168.1.10:47474"), at)
	if p, _ := entry(s, victim.id); p.udpTS != genuine.TS {
		t.Fatalf("genuine datagram not accepted: ts %d, want %d", p.udpTS, genuine.TS)
	}
}

// TestReplayedOlderAnnouncementIgnored: an older genuine announcement (captured
// earlier and replayed) changes neither the info nor the addresses: from the
// device's own address it is ignored before the signature check, from any other
// address it is invalid.
func TestReplayedOlderAnnouncementIgnored(t *testing.T) {
	s := tableService(t, newSelf(t, "Me", 50311))
	victim := newTestPeer(t, "Studio Mac", 47474, "192.168.1.10")
	t0 := time.Now()
	old := victim.datagram(t, protocol.AnnounceHello, false)
	s.handleDatagram(old, ap("192.168.1.10:47474"), t0)
	renamed := victim.info
	renamed.Name, renamed.Receive = "Studio Mac (trusted only)", protocol.ReceiveTrusted
	s.handleDatagram(victim.datagramWith(t, protocol.AnnounceHello, false, victim.nextTS(), renamed), ap("192.168.1.10:47474"), t0.Add(5*time.Second))
	want, _ := entry(s, victim.id)
	if want.info != renamed {
		t.Fatalf("newer announcement not applied: %+v", want.info)
	}
	received0, invalid0, ignored0 := counters(s)
	s.handleDatagram(old, ap("192.168.1.10:47474"), t0.Add(6*time.Second))
	s.handleDatagram(old, ap("192.168.1.66:47474"), t0.Add(7*time.Second))
	got, _ := entry(s, victim.id)
	if got.info != renamed || !slices.Equal(addrList(got), []string{"192.168.1.10:47474"}) || !got.udpSeen.Equal(want.udpSeen) {
		t.Fatalf("replay changed the entry: %+v %v", got.info, addrList(got))
	}
	if received, invalid, ignored := counters(s); received != received0 || invalid-invalid0 != 1 || ignored-ignored0 != 1 {
		t.Fatalf("counters received %d->%d invalid %d->%d ignored %d->%d", received0, received, invalid0, invalid, ignored0, ignored)
	}
}

// TestEqualTimestampCopiesOnlyFillFreeSlots: the same datagram arriving over
// another of the device's addresses (equal ts) may only fill a free address slot
// behind the others: it never evicts an address, never moves one, never comes
// first, never changes the info or extends the device's freshness; a copy
// arriving later than dupWindow is a replay and ignored.
func TestEqualTimestampCopiesOnlyFillFreeSlots(t *testing.T) {
	s := tableService(t, newSelf(t, "Me", 50312))
	victim := newTestPeer(t, "Multi Homed", 47474, "192.168.1.10", "192.168.1.11", "192.168.1.12", "192.168.1.13", "192.168.1.14")
	t0 := time.Now()
	ts := victim.nextTS()
	first := victim.datagramWith(t, protocol.AnnounceHello, false, ts, victim.info)
	s.handleDatagram(first, ap("192.168.1.10:47474"), t0)
	s.handleDatagram(first, ap("192.168.1.11:47474"), t0.Add(20*time.Millisecond)) // Wi-Fi copy
	p, _ := entry(s, victim.id)
	if got := addrList(p); !slices.Equal(got, []string{"192.168.1.10:47474", "192.168.1.11:47474"}) {
		t.Fatalf("addrs after a copy = %v", got)
	}
	// Another datagram with the same ts and different content (only the key holder
	// can make one, e.g. two processes sharing the identity): address only.
	other := victim.info
	other.Name, other.Port, other.Receive = "Renamed", 50000, protocol.ReceiveOff
	s.handleDatagram(victim.datagramWith(t, protocol.AnnounceHello, false, ts, other), ap("192.168.1.12:9"), t0.Add(40*time.Millisecond))
	p, _ = entry(s, victim.id)
	if p.info != victim.info || !p.udpSeen.Equal(t0) || p.udpSrc != ap("192.168.1.10:47474") {
		t.Fatalf("a copy changed the entry: %+v seen %v src %v", p.info, p.udpSeen, p.udpSrc)
	}
	// The last free slot is filled; a copy from a fifth address finds no free slot
	// and evicts nothing.
	s.handleDatagram(first, ap("192.168.1.13:47474"), t0.Add(60*time.Millisecond))
	s.handleDatagram(first, ap("192.168.1.14:47474"), t0.Add(80*time.Millisecond))
	full := []string{"192.168.1.10:47474", "192.168.1.11:47474", "192.168.1.12:50000", "192.168.1.13:47474"}
	if p, _ = entry(s, victim.id); !slices.Equal(addrList(p), full) {
		t.Fatalf("addrs = %v, want %v", addrList(p), full)
	}
	// A copy from a listed address refreshes it where it is.
	s.handleDatagram(first, ap("192.168.1.13:47474"), t0.Add(900*time.Millisecond))
	if p, _ = entry(s, victim.id); !slices.Equal(addrList(p), full) || !p.addrs[3].seen.Equal(t0.Add(900*time.Millisecond)) {
		t.Fatalf("refreshing copy: addrs %v seen %v", addrList(p), p.addrs[3].seen)
	}
	// The next round's newest datagram, from the fifth address, comes first (the
	// first address was confirmed more than stickyWindow ago); its copies from the
	// other addresses only refresh them, and the list stays at maxAddrs.
	second := victim.datagram(t, protocol.AnnounceHello, false)
	t1 := t0.Add(5 * time.Second)
	s.handleDatagram(second, ap("192.168.1.14:47474"), t1)
	for i, src := range []string{"192.168.1.10:47474", "192.168.1.11:47474", "192.168.1.13:47474"} {
		s.handleDatagram(second, ap(src), t1.Add(time.Duration(i+1)*10*time.Millisecond))
	}
	if p, _ = entry(s, victim.id); !slices.Equal(addrList(p), []string{"192.168.1.14:47474", "192.168.1.10:47474", "192.168.1.11:47474", "192.168.1.12:50000"}) {
		t.Fatalf("next round: addrs %v", addrList(p))
	}
	// A copy of the newest datagram after dupWindow is a replay and is ignored.
	_, _, ignored0 := counters(s)
	s.handleDatagram(second, ap("192.168.1.13:47474"), t1.Add(dupWindow+500*time.Millisecond))
	if _, _, ignored := counters(s); ignored != ignored0+1 {
		t.Fatal("late copy not counted as ignored")
	}
	// Copies do not keep the device online: it expires Expiry after the newest
	// datagram.
	s.expire(t1.Add(s.opts.Expiry + time.Second))
	if _, ok := entry(s, victim.id); ok {
		t.Fatal("device did not expire")
	}
}

// remembered returns the timestamp remembered for id and when it was remembered.
func remembered(s *Service, id string) (int64, time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.gone.byID[id]
	if e == nil {
		return 0, time.Time{}, false
	}
	r := e.Value.(*rememberedTS)
	return r.ts, r.at, true
}

// TestByeRules: forged byes, relayed byes and replayed older byes are ignored; a
// genuine newer bye from any of the device's own addresses removes it, and
// replayed older datagrams cannot bring it back for tsMemoryFor.
func TestByeRules(t *testing.T) {
	s := tableService(t, newSelf(t, "Me", 50313))
	victim := newTestPeer(t, "MacBook Pro", 47474, "192.168.1.3", "10.0.0.9")
	attacker := newTestKey(t)
	t0 := time.Now()
	oldBye := victim.datagram(t, protocol.AnnounceBye, false) // from an earlier session, captured
	ann := victim.datagram(t, protocol.AnnounceHello, false)
	s.handleDatagram(ann, ap("192.168.1.3:47474"), t0)

	forged := map[string][]byte{
		"unsigned bye":            unsignedDatagram(t, protocol.AnnounceBye, false, victim.info),
		"bye with another key":    encodeWire(t, attacker.wire(t, protocol.AnnounceBye, false, victim.nextTS(), "", victim.addrs, mustJSON(t, victim.info))),
		"announcement turned bye": []byte(strings.Replace(string(victim.datagram(t, protocol.AnnounceHello, false)), `"type":"announce"`, `"type":"bye"`, 1)),
	}
	_, invalid0, _ := counters(s)
	for name, b := range forged {
		// From the victim's own address: the source address alone proves nothing.
		s.handleDatagram(b, ap("192.168.1.3:47474"), t0.Add(time.Second))
		if _, ok := entry(s, victim.id); !ok {
			t.Fatalf("%s removed the device", name)
		}
	}
	// A genuine (newer) bye relayed from an address that is not the device's.
	relayed := victim.datagram(t, protocol.AnnounceBye, false)
	s.handleDatagram(relayed, ap("192.168.1.66:47474"), t0.Add(1500*time.Millisecond))
	if _, ok := entry(s, victim.id); !ok {
		t.Fatal("a relayed bye removed the device")
	}
	if _, invalid, _ := counters(s); invalid-invalid0 != uint64(len(forged))+1 {
		t.Fatalf("%d of %d forged or relayed byes counted as invalid", invalid-invalid0, len(forged)+1)
	}
	s.handleDatagram(oldBye, ap("192.168.1.3:47474"), t0.Add(2*time.Second))
	if _, ok := entry(s, victim.id); !ok {
		t.Fatal("a replayed older bye removed the device")
	}

	// The genuine bye, newer than everything, from another address of the device.
	bye := victim.datagram(t, protocol.AnnounceBye, false)
	s.handleDatagram(bye, ap("10.0.0.9:47474"), t0.Add(3*time.Second))
	if _, ok := entry(s, victim.id); ok {
		t.Fatal("the genuine bye was ignored")
	}
	// Replays of older datagrams (and of byes, which do not extend how long the
	// device is remembered) do not resurrect it...
	for i, b := range [][]byte{ann, bye, relayed, ann} {
		s.handleDatagram(b, ap("192.168.1.3:47474"), t0.Add(time.Duration(4+i)*time.Second))
		if _, ok := entry(s, victim.id); ok {
			t.Fatalf("replay %d brought the device back", i)
		}
	}
	var byeTS int64
	{
		var w wireAnnouncement
		_ = json.Unmarshal(bye, &w)
		byeTS = w.TS
	}
	if ts, at, ok := remembered(s, victim.id); !ok || ts != byeTS || !at.Equal(t0.Add(3*time.Second)) {
		t.Fatalf("remembered ts %d at %v (ok=%v), want %d at %v", ts, at, ok, byeTS, t0.Add(3*time.Second))
	}
	// ...not even right before the memory ends...
	s.handleDatagram(ann, ap("192.168.1.3:47474"), t0.Add(3*time.Second+tsMemoryFor-time.Second))
	if _, ok := entry(s, victim.id); ok {
		t.Fatal("replay within tsMemoryFor brought the device back")
	}
	// ...but a newer announcement does.
	s.handleDatagram(victim.datagram(t, protocol.AnnounceHello, false), ap("192.168.1.3:47474"), t0.Add(10*time.Second))
	if p, ok := entry(s, victim.id); !ok || p.info != victim.info {
		t.Fatal("newer announcement after the bye was ignored")
	}
	if _, _, ok := remembered(s, victim.id); ok {
		t.Fatal("the remembered ts outlived the device's return")
	}
}

// TestClockWentBackwards: a device restarted with an earlier clock is ignored
// while its old entry lives and, once that expired, until its clock passes the
// remembered timestamp or tsMemoryFor has passed; the same after a bye.
func TestClockWentBackwards(t *testing.T) {
	s := tableService(t, newSelf(t, "Me", 50314))
	dev := newTestPeer(t, "Pi Without RTC", 47474, "192.168.1.20")
	t0 := time.Now()
	src := ap("192.168.1.20:47474")
	s.handleDatagram(dev.datagramWith(t, protocol.AnnounceHello, false, 10_000_000, dev.info), src, t0)

	restarted := dev.info
	restarted.Name = "Pi After Restart"
	s.handleDatagram(dev.datagramWith(t, protocol.AnnounceHello, false, 5_000_000, restarted), src, t0.Add(time.Second))
	if p, _ := entry(s, dev.id); p.info.Name != dev.info.Name {
		t.Fatalf("older timestamp accepted while the entry lives: %+v", p.info)
	}
	// The old entry expires (no newer datagram for Expiry): its ts is remembered.
	s.expire(t0.Add(s.opts.Expiry + time.Second))
	if _, ok := entry(s, dev.id); ok {
		t.Fatal("entry did not expire")
	}
	at := t0.Add(s.opts.Expiry + 2*time.Second)
	for _, ts := range []int64{5_000_001, 10_000_000} { // older, and equal ("not newer")
		s.handleDatagram(dev.datagramWith(t, protocol.AnnounceHello, false, ts, restarted), src, at)
		if _, ok := entry(s, dev.id); ok {
			t.Fatalf("ts %d accepted after expiry within tsMemoryFor", ts)
		}
	}
	// Once its clock passes the remembered ts, it is back.
	s.handleDatagram(dev.datagramWith(t, protocol.AnnounceHello, false, 10_000_001, restarted), src, at.Add(time.Second))
	if p, ok := entry(s, dev.id); !ok || p.info.Name != "Pi After Restart" || p.udpTS != 10_000_001 {
		t.Fatalf("device not accepted with a newer clock: %+v (ok=%v)", p.info, ok)
	}

	// After a bye the remembered ts guards for tsMemoryFor, then the device is
	// accepted again even with an older clock.
	s.handleDatagram(dev.datagramWith(t, protocol.AnnounceBye, false, 10_000_002, restarted), src, at.Add(2*time.Second))
	if _, ok := entry(s, dev.id); ok {
		t.Fatal("bye ignored")
	}
	s.handleDatagram(dev.datagramWith(t, protocol.AnnounceHello, false, 4_000_000, dev.info), src, at.Add(time.Minute))
	if _, ok := entry(s, dev.id); ok {
		t.Fatal("older timestamp accepted within tsMemoryFor after a bye")
	}
	later := at.Add(2*time.Second + tsMemoryFor + time.Second)
	s.expire(later)
	if _, _, ok := remembered(s, dev.id); ok {
		t.Fatal("remembered ts not forgotten after tsMemoryFor")
	}
	s.handleDatagram(dev.datagramWith(t, protocol.AnnounceHello, false, 4_000_001, dev.info), src, later)
	if p, ok := entry(s, dev.id); !ok || p.udpTS != 4_000_001 {
		t.Fatal("device not accepted after tsMemoryFor")
	}
}

// TestRememberedTimestampsAreBounded: at most maxRemembered devices are
// remembered (the least recently remembered make room), and only for
// tsMemoryFor.
func TestRememberedTimestampsAreBounded(t *testing.T) {
	var m tsMemory
	t0 := time.Now()
	for i := range maxRemembered + 5 {
		m.remember(testID(i+1), int64(i+1), t0.Add(time.Duration(i)*time.Millisecond))
	}
	now := t0.Add(time.Minute)
	if m.len() != maxRemembered {
		t.Fatalf("%d remembered, want %d", m.len(), maxRemembered)
	}
	for i := range 5 {
		if m.lookup(testID(i+1), now) != 0 {
			t.Fatalf("oldest entry %d kept", i+1)
		}
	}
	if got := m.lookup(testID(maxRemembered+5), now); got != maxRemembered+5 {
		t.Fatalf("newest entry = %d", got)
	}
	// Remembering a device again (with an older ts) keeps the newer ts and makes it
	// the most recently remembered: the next newcomer evicts the next oldest.
	half := t0.Add(tsMemoryFor / 2)
	m.remember(testID(6), 1, half)
	m.remember(testID(1_000_000), 7, half)
	if m.lookup(testID(6), half) != 6 || m.lookup(testID(7), half) != 0 || m.lookup(testID(1_000_000), half) != 7 {
		t.Fatalf("after re-remembering: 6=%d 7=%d new=%d", m.lookup(testID(6), half), m.lookup(testID(7), half), m.lookup(testID(1_000_000), half))
	}
	// Entries end tsMemoryFor after they were remembered.
	if m.lookup(testID(6), half.Add(tsMemoryFor)) != 0 {
		t.Fatal("entry outlived tsMemoryFor")
	}
	m.expire(t0.Add(tsMemoryFor + time.Minute))
	if m.len() != 2 {
		t.Fatalf("%d entries after expiry, want 2", m.len())
	}
	m.forget(testID(6))
	if m.len() != 1 || m.lookup(testID(6), half) != 0 {
		t.Fatal("forget did not forget")
	}
}

// fifteenCharAddrs returns n distinct dotted addresses of the maximal length.
func fifteenCharAddrs(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("192.168.%d.254", 200+i)
	}
	return out
}

// TestLongestDatagramFits: the largest datagram a device can make (64-rune name
// and 32-rune version of characters JSON escapes to 6 bytes, or 4-byte emoji,
// 32 addresses of 15 characters, a reply's recipient) stays within
// protocol.MaxAnnounceBytes and is accepted intact.
func TestLongestDatagramFits(t *testing.T) {
	addrs := fifteenCharAddrs(maxOwnAddrs)
	for _, tc := range []struct{ name, version string }{
		{strings.Repeat("<", protocol.MaxDeviceNameRunes), strings.Repeat("&", maxVersionRunes)},
		{strings.Repeat("🎉", protocol.MaxDeviceNameRunes), strings.Repeat("😀", maxVersionRunes)},
		{strings.Repeat(`"\`, protocol.MaxDeviceNameRunes/2), strings.Repeat(">", maxVersionRunes)},
	} {
		self := newSelf(t, tc.name, 65535)
		d := self.get()
		d.Version, d.Kind, d.Receive = tc.version, "desktop", protocol.ReceiveTrusted
		self.v.Store(&d)
		sender := tableService(t, self)
		setAddrs(sender, addrs...)
		if n := utf8.RuneCountInString(d.Name); n != protocol.MaxDeviceNameRunes {
			t.Fatalf("name has %d runes", n)
		}
		receiver := newSelf(t, "Receiver", 50316)
		for _, typ := range []protocol.AnnounceType{protocol.AnnounceHello, protocol.AnnounceReply, protocol.AnnounceBye} {
			to := ""
			if typ == protocol.AnnounceReply {
				to = receiver.id
			}
			b, ok := sender.payload(typ, true, to)
			if !ok {
				t.Fatalf("%s: no payload", typ)
			}
			if len(b) > protocol.MaxAnnounceBytes {
				t.Fatalf("%s datagram is %d bytes, limit %d", typ, len(b), protocol.MaxAnnounceBytes)
			}
			t.Logf("%s with a %d-byte name and %d addresses: %d bytes", typ, len(mustJSON(t, d.Name)), len(addrs), len(b))
			got := checkSigned(t, b)
			if got.dev != d || !slices.Equal(got.addrs, addrs) || got.to != to {
				t.Fatalf("decoded %+v %v %q, want %+v", got.dev, got.addrs, got.to, d)
			}
		}
		r := tableService(t, receiver)
		b, _ := sender.payload(protocol.AnnounceHello, false, "")
		r.handleDatagram(b, ap(addrs[len(addrs)-1]+":40000"), time.Now())
		if p, ok := entry(r, self.id); !ok || p.info != d {
			t.Fatalf("receiver got %+v (ok=%v)", p.info, ok)
		}
	}
}

// TestKeyCacheIsBounded: parsed keys are cached up to maxKeyCache entries; keys
// evicted from the cache still verify.
func TestKeyCacheIsBounded(t *testing.T) {
	s := tableService(t, newSelf(t, "Me", 50317))
	first := newTestPeer(t, "First", 4000, "10.1.0.1")
	now := time.Now()
	s.handleDatagram(first.datagram(t, protocol.AnnounceHello, false), ap("10.1.0.1:4000"), now)
	me := s.selfID()
	for i := range maxKeyCache + 10 {
		src := netip.AddrPortFrom(netip.AddrFrom4([4]byte{10, 2, byte(i >> 8), byte(i)}), 4000)
		p := newTestPeer(t, "Peer "+strconv.Itoa(i), 4000, src.Addr().String())
		s.handleDatagram(p.reply(t, me), src, now.Add(time.Millisecond))
	}
	if n := s.keys.len(); n > maxKeyCache {
		t.Fatalf("%d cached keys, limit %d", n, maxKeyCache)
	}
	renamed := first.info
	renamed.Name = "First Renamed"
	s.handleDatagram(first.datagramWith(t, protocol.AnnounceHello, false, first.nextTS(), renamed), ap("10.1.0.1:4000"), now.Add(2*time.Millisecond))
	if p, _ := entry(s, first.id); p.info.Name != "First Renamed" {
		t.Fatalf("datagram of a device whose key may have been evicted: %+v", p.info)
	}
	if _, invalid, _ := counters(s); invalid != 0 {
		t.Fatalf("%d valid datagrams counted as invalid", invalid)
	}
	// Keys that are not ECDSA P-256 are cached as unusable.
	var kc keyCache
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	der, _ := x509.MarshalPKIXPublicKey(&p384.PublicKey)
	if kc.get(der) != nil || kc.get([]byte("junk")) != nil || kc.len() != 2 {
		t.Fatal("unusable keys not cached as nil")
	}
}

// TestUnusableKeysAreInvalid: a device ID derived from a key of another kind (the
// signature made with that key) is not accepted: receivers only take ECDSA P-256.
func TestUnusableKeysAreInvalid(t *testing.T) {
	s := tableService(t, newSelf(t, "Me", 50318))
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Now().UnixMilli()
	addrs := []string{"10.3.0.1"}
	for name, k := range map[string]struct {
		pub  any
		sign func(msg []byte) []byte
	}{
		"P-384": {&p384.PublicKey, func(msg []byte) []byte {
			d := sha256.Sum256(msg)
			sig, _ := ecdsa.SignASN1(rand.Reader, p384, d[:])
			return sig
		}},
		"Ed25519": {edPub, func(msg []byte) []byte { return ed25519.Sign(edPriv, msg) }},
	} {
		der, err := x509.MarshalPKIXPublicKey(k.pub)
		if err != nil {
			t.Fatal(err)
		}
		dev := devInfo(fingerprint(der), name, 4000)
		devJSON := mustJSON(t, dev)
		w := wireAnnouncement{
			Magic: protocol.AnnounceMagic, Proto: 1, Type: protocol.AnnounceHello, TS: ts, Addrs: addrs,
			Key: base64.StdEncoding.EncodeToString(der), Device: devJSON,
			Sig: base64.StdEncoding.EncodeToString(k.sign(signedBytes(protocol.AnnounceHello, false, ts, "", addrs, devJSON))),
		}
		_, invalid0, _ := counters(s)
		s.handleDatagram(encodeWire(t, w), ap("10.3.0.1:4000"), time.Now())
		if _, ok := entry(s, dev.ID); ok {
			t.Fatalf("%s key accepted", name)
		}
		if _, invalid, _ := counters(s); invalid != invalid0+1 {
			t.Fatalf("%s datagram not counted as invalid", name)
		}
	}
}

// TestUnsignedDatagramsAreLogged: announcements in the format of builds before
// signed discovery are invalid; one log line (at most every 10 minutes) names
// such a device so the user can tell why it is missing.
func TestUnsignedDatagramsAreLogged(t *testing.T) {
	logs := newLogSink(t)
	self := newSelf(t, "Me", 50319)
	s := New(Options{Self: self.get, Signer: self.priv, Logf: logs.logf})
	defer s.Close()
	old := devInfo(testID(0x0d), "Old Laptop", 47474)
	now := time.Now()
	for i := range 3 {
		s.handleDatagram(unsignedDatagram(t, protocol.AnnounceHello, i == 0, old), ap("192.168.1.77:47474"), now)
	}
	if _, invalid, _ := counters(s); invalid != 3 || len(s.Peers()) != 0 {
		t.Fatalf("invalid = %d, peers %v", invalid, s.Peers())
	}
	want := `discovery: ignoring unsigned announcements from 192.168.1.77 ("Old Laptop"): that device needs a newer ChimeraLink`
	if got := logs.String(); got != want {
		t.Fatalf("log:\n%s\nwant:\n%s", got, want)
	}
}

// TestOlderFormatDatagramsAreLogged: signed datagrams in the format of builds
// before discovery v2 (no addrs; signed over "chimeralink-announce-v1") are invalid,
// and one log line (at most every 10 minutes) names such a device.
func TestOlderFormatDatagramsAreLogged(t *testing.T) {
	logs := newLogSink(t)
	self := newSelf(t, "Me", 50320)
	s := New(Options{Self: self.get, Signer: self.priv, Logf: logs.logf})
	defer s.Close()
	old := newTestPeer(t, "Round One", 47474, "192.168.1.78")
	now := time.Now()
	for i := range 3 {
		s.handleDatagram(old.v1Datagram(t, protocol.AnnounceHello, i == 0), ap("192.168.1.78:47474"), now)
	}
	if _, invalid, _ := counters(s); invalid != 3 || len(s.Peers()) != 0 {
		t.Fatalf("invalid = %d, peers %v", invalid, s.Peers())
	}
	want := `discovery: ignoring announcements in an older format from 192.168.1.78 ("Round One"): that device needs a newer ChimeraLink`
	if got := logs.String(); got != want {
		t.Fatalf("log:\n%s\nwant:\n%s", got, want)
	}
}
