package discovery

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"chimeralink/internal/protocol"
)

// TestLoopbackDiscoveryRenameAndBye: two services find each other through
// ExtraTargets on loopback, a rename propagates through AnnounceNow, and Close
// removes the device from the other side at once (bye).
func TestLoopbackDiscoveryRenameAndBye(t *testing.T) {
	logs := newLogSink(t)
	pa, pb := freeUDPPort(t), freeUDPPort(t)
	selfA := newSelf(t, "Alpha", 50001)
	selfB := newSelf(t, "Bravo", 50002)
	var changesA, changesB atomic.Int32

	optsA := loopbackOptions(pa, selfA, logs, fmt.Sprintf("127.0.0.1:%d", pb))
	optsA.Interval = time.Hour // only the startup query, replies and AnnounceNow
	optsA.OnChange = func() { changesA.Add(1) }
	optsB := loopbackOptions(pb, selfB, logs, fmt.Sprintf("127.0.0.1:%d", pa))
	optsB.Interval = time.Hour
	optsB.OnChange = func() { changesB.Add(1) }
	a := startService(t, optsA)
	b := startService(t, optsB)

	waitFor(t, 2*time.Second, "mutual discovery", func() bool {
		return len(a.Peers()) == 1 && len(b.Peers()) == 1
	})
	checkPeer := func(s *Service, want protocol.DeviceInfo, wantAddr string) {
		t.Helper()
		p, ok := s.Lookup(want.ID)
		if !ok {
			t.Fatalf("peer %s not found", want.Name)
		}
		if p.Info != want {
			t.Errorf("info = %+v, want %+v", p.Info, want)
		}
		if !slices.Equal(p.Addrs, []string{wantAddr}) {
			t.Errorf("addrs = %v, want [%s]", p.Addrs, wantAddr)
		}
		if p.Source != SourceBroadcast {
			t.Errorf("source = %q, want %q", p.Source, SourceBroadcast)
		}
		if time.Since(p.LastSeen) > 5*time.Second {
			t.Errorf("last seen %v", p.LastSeen)
		}
	}
	checkPeer(a, selfB.get(), "127.0.0.1:50002")
	checkPeer(b, selfA.get(), "127.0.0.1:50001")
	waitFor(t, time.Second, "OnChange calls", func() bool {
		return changesA.Load() > 0 && changesB.Load() > 0
	})

	selfA.setName("Alpha Prime")
	a.AnnounceNow()
	waitFor(t, 2*time.Second, "rename to propagate", func() bool {
		p, ok := b.Lookup(selfA.get().ID)
		return ok && p.Info.Name == "Alpha Prime"
	})

	before := changesB.Load()
	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitFor(t, 500*time.Millisecond, "bye to remove the peer", func() bool { return len(b.Peers()) == 0 })
	waitFor(t, time.Second, "OnChange after bye", func() bool { return changesB.Load() > before })
	if err := a.Close(); err != nil { // idempotent
		t.Fatalf("second Close: %v", err)
	}
	if st := a.Stats(); st.UDPPort != 0 {
		t.Errorf("UDPPort after Close = %d, want 0", st.UDPPort)
	}
	if err := a.Start(context.Background()); err == nil {
		t.Errorf("Start after Close succeeded")
	}
	if strings.Contains(logs.String(), "did not stop") {
		t.Errorf("goroutines did not stop:\n%s", logs)
	}
}

// TestLoopbackExpiryWithoutBye: a device that vanishes without a bye expires.
func TestLoopbackExpiryWithoutBye(t *testing.T) {
	logs := newLogSink(t)
	pa, pb := freeUDPPort(t), freeUDPPort(t)
	selfA := newSelf(t, "Alpha", 50003)
	selfB := newSelf(t, "Bravo", 50004)
	optsA := loopbackOptions(pa, selfA, logs, fmt.Sprintf("127.0.0.1:%d", pb))
	optsB := loopbackOptions(pb, selfB, logs, fmt.Sprintf("127.0.0.1:%d", pa))
	for _, o := range []*Options{&optsA, &optsB} {
		o.Interval = 50 * time.Millisecond
		o.Expiry = 400 * time.Millisecond
	}
	a := startService(t, optsA)
	b := startService(t, optsB)
	waitFor(t, 2*time.Second, "mutual discovery", func() bool {
		return len(a.Peers()) == 1 && len(b.Peers()) == 1
	})
	// Periodic announcements keep the peers alive well past Expiry.
	time.Sleep(600 * time.Millisecond)
	if len(a.Peers()) != 1 || len(b.Peers()) != 1 {
		t.Fatalf("peers expired although announcements continue")
	}

	killed := time.Now()
	a.closeWithoutBye()
	waitFor(t, 3*time.Second, "expiry", func() bool { return len(b.Peers()) == 0 })
	if el := time.Since(killed); el < 250*time.Millisecond {
		t.Fatalf("peer vanished after %v; expected expiry (~400 ms), was a bye sent?", el)
	}
}

// TestInvalidDatagramsAreIgnored sends hostile, malformed, unsigned and forged
// datagrams: each one counts as invalid and changes nothing.
func TestInvalidDatagramsAreIgnored(t *testing.T) {
	logs := newLogSink(t)
	port := freeUDPPort(t)
	self := newSelf(t, "Sierra", 50010)
	opts := loopbackOptions(port, self, logs)
	opts.Interval = time.Hour
	s := startService(t, opts)
	c := listenLoopback(t)
	dst := loopbackDst(port)

	peer := newTestPeer(t, "Peer", 50077)
	other := newTestKey(t)
	// enc returns a correctly signed announcement of peer, then lets mut change it
	// (so the change is not covered by the signature unless mut re-signs).
	enc := func(mut func(w *wireAnnouncement)) []byte {
		w := peer.wireOf(t, protocol.AnnounceHello, false, peer.nextTS(), "", peer.info)
		if mut != nil {
			mut(&w)
		}
		return encodeWire(t, w)
	}
	// signed is enc with mut's change signed by peer: valid signature, invalid
	// content.
	signed := func(mut func(w *wireAnnouncement)) []byte {
		return enc(func(w *wireAnnouncement) {
			mut(w)
			peer.resign(t, w)
		})
	}
	// signedDev returns an announcement whose device info mut changed before
	// signing: the signature is valid, the content is not.
	signedDev := func(mut func(d *protocol.DeviceInfo)) []byte {
		d := peer.info
		mut(&d)
		return peer.datagramWith(t, protocol.AnnounceHello, false, peer.nextTS(), d)
	}
	valid := string(enc(nil))
	renamed := peer.info
	renamed.Name, renamed.Receive = "Peer", protocol.ReceiveOff
	cases := []struct {
		name string
		data []byte
	}{
		{"empty", []byte{}},
		{"not json", []byte("hello chimeralink")},
		{"json array", []byte(`[1,2,3]`)},
		{"json null", []byte(`null`)},
		{"bad magic", enc(func(w *wireAnnouncement) { w.Magic = "airdrop" })},
		{"wrong proto", enc(func(w *wireAnnouncement) { w.Proto = 2 })},
		{"unknown type", enc(func(w *wireAnnouncement) { w.Type = "hello" })},
		{"short id", signedDev(func(d *protocol.DeviceInfo) { d.ID = "abc" })},
		{"uppercase id", signedDev(func(d *protocol.DeviceInfo) { d.ID = strings.ToUpper(peer.id) })},
		{"device protocol", signedDev(func(d *protocol.DeviceInfo) { d.Protocol = 2 })},
		{"port 0", signedDev(func(d *protocol.DeviceInfo) { d.Port = 0 })},
		{"port too large", signedDev(func(d *protocol.DeviceInfo) { d.Port = 70000 })},
		{"blank name", signedDev(func(d *protocol.DeviceInfo) { d.Name = " \t\u0000\u200b " })},
		{"trailing data", []byte(valid + ` {}`)},
		{"wrong field type", []byte(strings.Replace(valid, `"proto":1`, `"proto":"1"`, 1))},
		{"device not an object", enc(func(w *wireAnnouncement) { w.Device = json.RawMessage(`"Peer"`) })},
		{"no device", []byte(strings.Replace(valid, `"device":`, `"gadget":`, 1))},
		{"oversize", signedDev(func(d *protocol.DeviceInfo) { d.Version = strings.Repeat("x", 5000) })},
		// Signatures (docs/SPEC.md §2.2).
		{"unsigned (old format)", unsignedDatagram(t, protocol.AnnounceHello, false, peer.info)},
		{"no ts", enc(func(w *wireAnnouncement) { w.TS = 0 })},
		{"negative ts", enc(func(w *wireAnnouncement) { w.TS = -w.TS })},
		{"no key", enc(func(w *wireAnnouncement) { w.Key = "" })},
		{"no sig", enc(func(w *wireAnnouncement) { w.Sig = "" })},
		{"key not base64", enc(func(w *wireAnnouncement) { w.Key = "not base64!" })},
		{"sig not base64", enc(func(w *wireAnnouncement) { w.Sig = "not base64!" })},
		{"another device's key", enc(func(w *wireAnnouncement) {
			w.Key = other.keyB64()
			other.resign(t, w)
		})},
		{"tampered device", enc(func(w *wireAnnouncement) { w.Device = mustJSON(t, renamed) })},
		{"re-encoded device", reencodeDevice(t, enc(nil))},
		{"tampered type", enc(func(w *wireAnnouncement) { w.Type, w.To = protocol.AnnounceReply, self.id })},
		{"tampered query", enc(func(w *wireAnnouncement) { w.Query = true })},
		{"tampered ts", enc(func(w *wireAnnouncement) { w.TS++ })},
		{"tampered addrs", enc(func(w *wireAnnouncement) { w.Addrs = []string{"127.0.0.1", "10.9.9.9"} })},
		{"tampered to", enc(func(w *wireAnnouncement) {
			*w = peer.wireOf(t, protocol.AnnounceReply, false, w.TS, other.id, peer.info)
			w.To = self.id
		})},
		{"garbage signature", enc(func(w *wireAnnouncement) { w.Sig = base64.StdEncoding.EncodeToString([]byte("garbage")) })},
		{"signature of another datagram", enc(func(w *wireAnnouncement) {
			w.Sig = peer.sign(t, protocol.AnnounceBye, false, w.TS, w.To, w.Addrs, w.Device)
		})},
		// Discovery v2: addresses and recipients (signed by the device itself).
		{"signed in the older format (no addrs)", peer.v1Datagram(t, protocol.AnnounceHello, false)},
		{"addrs null", signed(func(w *wireAnnouncement) { w.Addrs = nil })},
		{"addrs empty", signed(func(w *wireAnnouncement) { w.Addrs = []string{} })},
		{"source not in addrs", signed(func(w *wireAnnouncement) { w.Addrs = []string{"10.0.0.1"} })},
		{"too many addrs", signed(func(w *wireAnnouncement) {
			w.Addrs = append(fifteenCharAddrs(maxOwnAddrs), "127.0.0.1")
		})},
		{"addr with a port", signed(func(w *wireAnnouncement) { w.Addrs = []string{"127.0.0.1:50077"} })},
		{"addr with leading zeros", signed(func(w *wireAnnouncement) { w.Addrs = []string{"127.000.000.001"} })},
		{"addr in IPv6 notation", signed(func(w *wireAnnouncement) { w.Addrs = []string{"::ffff:127.0.0.1"} })},
		{"addrs joined in one entry", signed(func(w *wireAnnouncement) { w.Addrs = []string{"127.0.0.1,10.0.0.1"} })},
		{"announce with a recipient", signed(func(w *wireAnnouncement) { w.To = self.id })},
		{"bye with a recipient", signed(func(w *wireAnnouncement) { w.Type, w.To = protocol.AnnounceBye, self.id })},
		{"reply without a recipient", signed(func(w *wireAnnouncement) { w.Type = protocol.AnnounceReply })},
		{"reply to an upper-case ID", signed(func(w *wireAnnouncement) {
			w.Type, w.To = protocol.AnnounceReply, strings.ToUpper(self.id)
		})},
		{"reply to another device", signed(func(w *wireAnnouncement) { w.Type, w.To = protocol.AnnounceReply, other.id })},
	}
	for _, tc := range cases {
		sendRaw(t, c, dst, tc.data)
	}
	waitFor(t, 2*time.Second, "invalid counter", func() bool {
		return s.Stats().Invalid == uint64(len(cases))
	})

	// Our own ID (multicast loopback) is dropped without counting as received.
	sendRaw(t, c, dst, encodeWire(t, self.wire(t, protocol.AnnounceHello, true, nextTS(time.Now()), "", []string{"127.0.0.1"}, mustJSON(t, self.get()))))
	waitFor(t, time.Second, "own datagram dropped", func() bool { return s.ownDropped.Load() == 1 })
	if st := s.Stats(); st.Received != 0 || st.Invalid != uint64(len(cases)) || len(s.Peers()) != 0 {
		t.Fatalf("after invalid datagrams: stats %+v, peers %v", st, s.Peers())
	}
	if _, _, ok := readAnnouncement(t, c, 200*time.Millisecond); ok {
		t.Fatalf("service replied to an invalid or own datagram")
	}

	// A valid announcement with hostile field values is accepted, cleaned up.
	// Unknown fields are ignored (forward compatibility), in the envelope and in
	// the (signed) device value alike.
	hostileDev := peer.info
	hostileDev.Name = "  Evil\u0007 PC\n\u202e "
	hostileDev.Platform = "toaster"
	hostileDev.Receive = "bogus"
	hostileDev.Kind = "Phone"
	devJSON := mustJSON(t, hostileDev)
	devJSON = append([]byte(`{"gadget":[1,{"x":2}],`), devJSON[1:]...)
	hostile := string(encodeWire(t, peer.wire(t, protocol.AnnounceHello, false, peer.nextTS(), "", peer.addrs, devJSON)))
	hostile = strings.Replace(hostile, `{"magic"`, `{"future":{"x":[1,2]},"magic"`, 1)
	sendRaw(t, c, dst, []byte(hostile))
	waitFor(t, time.Second, "valid datagram", func() bool { return len(s.Peers()) == 1 })
	p := s.Peers()[0]
	want := peer.info
	want.Name, want.Platform, want.Receive, want.Kind = "Evil PC", protocol.PlatformOther, protocol.ReceiveEveryone, "unknown"
	if p.Info != want {
		t.Errorf("info = %+v, want %+v", p.Info, want)
	}
	if !slices.Equal(p.Addrs, []string{"127.0.0.1:50077"}) || p.Source != SourceBroadcast {
		t.Errorf("addrs %v source %q", p.Addrs, p.Source)
	}
	if st := s.Stats(); st.Received != 1 || st.Invalid != uint64(len(cases)) {
		t.Errorf("stats %+v", st)
	}

	// A bye removes the device immediately.
	sendRaw(t, c, dst, peer.datagram(t, protocol.AnnounceBye, false))
	waitFor(t, time.Second, "bye", func() bool { return len(s.Peers()) == 0 })
}

// TestRepliesAndRateLimit checks the reply rules: queries and announcements from
// unseen devices are answered, at most once per second per device. Every reply
// is signed (readAnnouncement checks).
func TestRepliesAndRateLimit(t *testing.T) {
	logs := newLogSink(t)
	port := freeUDPPort(t)
	self := newSelf(t, "Romeo", 50020)
	opts := loopbackOptions(port, self, logs)
	opts.Interval = time.Hour
	s := startService(t, opts)
	c := listenLoopback(t)
	dst := loopbackDst(port)

	var lastTS int64
	expectReply := func(what string, to *testPeer) {
		t.Helper()
		a, src, ok := readAnnouncement(t, c, time.Second)
		if !ok {
			t.Fatalf("%s: no reply", what)
		}
		if a.Type != protocol.AnnounceReply || a.Query || a.Device != self.get() || a.Magic != protocol.AnnounceMagic || a.To != to.id {
			t.Fatalf("%s: unexpected reply %+v", what, a)
		}
		if int(src.Port()) != port {
			t.Fatalf("%s: reply from port %d, want %d", what, src.Port(), port)
		}
		if a.TS <= lastTS {
			t.Fatalf("%s: timestamp %d after %d", what, a.TS, lastTS)
		}
		lastTS = a.TS
	}
	expectNoReply := func(what string) {
		t.Helper()
		if a, _, ok := readAnnouncement(t, c, 300*time.Millisecond); ok {
			t.Fatalf("%s: unexpected datagram %+v", what, a)
		}
	}

	x := newTestPeer(t, "Xray", 50080)
	sendRaw(t, c, dst, x.datagram(t, protocol.AnnounceHello, true))
	first := time.Now()
	expectReply("first query", x)
	sendRaw(t, c, dst, x.datagram(t, protocol.AnnounceHello, true))
	expectNoReply("second query within 1 s")
	time.Sleep(time.Until(first.Add(1100 * time.Millisecond)))
	sendRaw(t, c, dst, x.datagram(t, protocol.AnnounceHello, true))
	expectReply("query after 1 s", x)

	// Plain announcements: answered for a device not heard from recently only.
	y := newTestPeer(t, "Yankee", 50081)
	sendRaw(t, c, dst, y.datagram(t, protocol.AnnounceHello, false))
	expectReply("announcement from an unseen device", y)
	time.Sleep(1100 * time.Millisecond)
	sendRaw(t, c, dst, y.datagram(t, protocol.AnnounceHello, false))
	expectNoReply("announcement from a device seen recently")

	// Replies (addressed to us) are recorded but never answered; replies meant
	// for another device are invalid.
	z := newTestPeer(t, "Zulu", 50082)
	sendRaw(t, c, dst, z.reply(t, x.id))
	expectNoReply("reply to another device")
	sendRaw(t, c, dst, z.reply(t, self.id))
	expectNoReply("reply datagram")
	waitFor(t, time.Second, "reply recorded", func() bool { _, ok := s.Lookup(z.id); return ok })
	if st := s.Stats(); st.Invalid != 1 {
		t.Fatalf("invalid = %d, want 1 (the reply meant for another device)", st.Invalid)
	}

	// Copies (same datagram again) are not answered either, even past the 1 s
	// reply gap: they are not news.
	q := newTestPeer(t, "Quebec", 50083)
	query := q.datagram(t, protocol.AnnounceHello, true)
	sendRaw(t, c, dst, query)
	expectReply("query from Quebec", q)
	time.Sleep(1100 * time.Millisecond)
	sendRaw(t, c, dst, query)
	expectNoReply("replayed query")

	// Learn on a device known by broadcast keeps the broadcast source and the
	// UDP-confirmed first address, adding the learned address after it.
	s.Learn(y.info, "192.168.50.5")
	p, ok := s.Lookup(y.id)
	if !ok || p.Source != SourceBroadcast || !slices.Equal(p.Addrs, []string{"127.0.0.1:50081", "192.168.50.5:50081"}) {
		t.Fatalf("after Learn: %+v (ok=%v)", p, ok)
	}
	if got := peerNames(s.Peers()); !slices.Equal(got, []string{"Quebec", "Xray", "Yankee", "Zulu"}) {
		t.Errorf("peers = %v", got)
	}
}

// TestFallbackPortAndSharing: two services share a port; a service whose port is
// taken exclusively falls back to an ephemeral one and then always queries.
func TestFallbackPortAndSharing(t *testing.T) {
	logs := newLogSink(t)
	shared := freeUDPPort(t)
	s1 := startService(t, loopbackOptions(shared, newSelf(t, "One", 50061), logs))
	s2 := startService(t, loopbackOptions(shared, newSelf(t, "Two", 50062), logs))
	if s1.Stats().UDPPort != shared || s2.Stats().UDPPort != shared {
		t.Fatalf("port %d not shared", shared)
	}
	if runtime.GOOS == "windows" {
		return // SO_REUSEADDR on Windows can bind over a non-reusing socket
	}
	// A wildcard socket without SO_REUSEADDR/SO_REUSEPORT owns the port exclusively.
	blocker, err := net.ListenPacket("udp4", ":0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer blocker.Close()
	busyPort := blocker.LocalAddr().(*net.UDPAddr).Port
	c := listenLoopback(t)
	opts := loopbackOptions(busyPort, newSelf(t, "Three", 50063), logs, c.LocalAddr().String())
	opts.Interval = 50 * time.Millisecond
	s3 := New(opts)
	if err := s3.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer s3.Close()
	if p := s3.Stats().UDPPort; p == busyPort || p == 0 {
		t.Fatalf("UDPPort = %d, want an ephemeral port", p)
	}
	for i := range 3 {
		a, _, ok := readAnnouncement(t, c, time.Second)
		if !ok || a.Type != protocol.AnnounceHello || !a.Query {
			t.Fatalf("announcement %d = %+v (ok=%v), want a query", i, a, ok)
		}
	}
}

// TestStartContextCancelCloses: cancelling Start's context shuts the service down.
func TestStartContextCancelCloses(t *testing.T) {
	logs := newLogSink(t)
	s := New(loopbackOptions(freeUDPPort(t), newSelf(t, "Ctx", 50064), logs))
	ctx, cancel := context.WithCancel(context.Background())
	if err := s.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := s.Start(ctx); err == nil {
		t.Fatalf("second Start succeeded")
	}
	cancel()
	waitFor(t, 3*time.Second, "shutdown", func() bool { return s.Stats().UDPPort == 0 })
	_ = s.Close()
}

// TestStartRequiresSelf: Self is mandatory.
func TestStartRequiresSelf(t *testing.T) {
	s := New(Options{})
	if err := s.Start(context.Background()); err == nil {
		t.Fatal("Start without Self succeeded")
	}
	_ = s.Close()
}

// TestCloseStopsGoroutines: no goroutine survives Close.
func TestCloseStopsGoroutines(t *testing.T) {
	logs := newLogSink(t)
	base := runtime.NumGoroutine()
	fp := newFakeProber()
	pa, pb := freeUDPPort(t), freeUDPPort(t)
	optsA := loopbackOptions(pa, newSelf(t, "A", 50065), logs, fmt.Sprintf("127.0.0.1:%d", pb))
	optsB := loopbackOptions(pb, newSelf(t, "B", 50066), logs, fmt.Sprintf("127.0.0.1:%d", pa))
	for _, o := range []*Options{&optsA, &optsB} {
		o.Interval = 20 * time.Millisecond
		o.ProbeInterval = 20 * time.Millisecond
		o.Probe = fp.probe
		o.NoAutoScan = false
		o.OnChange = func() {}
	}
	a, b := New(optsA), New(optsB)
	for _, s := range []*Service{a, b} {
		s.SetManual([]string{"10.9.8.7:4000"})
		if err := s.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		s.Refresh()
	}
	waitFor(t, 2*time.Second, "discovery", func() bool { return len(a.Peers()) == 1 && len(b.Peers()) == 1 })
	_ = a.Close()
	_ = b.Close()
	waitFor(t, 2*time.Second, "goroutines to exit", func() bool { return runtime.NumGoroutine() <= base })
	if strings.Contains(logs.String(), "did not stop") {
		t.Errorf("goroutines did not stop:\n%s", logs)
	}
}

func peerNames(ps []Peer) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.Info.Name
	}
	return out
}

// TestLoopbackSourcesNeedOptIn: datagrams from 127.0.0.0/8 are only accepted with
// Options.Loopback or a loopback extra target (several instances on one host).
func TestLoopbackSourcesNeedOptIn(t *testing.T) {
	logs := newLogSink(t)
	peer := newTestPeer(t, "Local", 50090)
	for _, tc := range []struct {
		name   string
		extra  []string
		accept bool
	}{
		{"no opt-in", nil, false},
		{"loopback extra target", []string{"127.0.0.1:9"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			port := freeUDPPort(t)
			opts := loopbackOptions(port, newSelf(t, "Me", 50091), logs, tc.extra...)
			opts.Loopback = false
			opts.Interval = time.Hour
			s := startService(t, opts)
			c := listenLoopback(t)
			sendRaw(t, c, loopbackDst(port), peer.datagram(t, protocol.AnnounceHello, false))
			waitFor(t, time.Second, "datagram counted", func() bool {
				st := s.Stats()
				return st.Received+st.Invalid == 1
			})
			if got := len(s.Peers()) == 1; got != tc.accept {
				t.Fatalf("accepted = %v, want %v (stats %+v)", got, tc.accept, s.Stats())
			}
		})
	}
}

// TestUnstartedService: every method is safe before Start and after Close.
func TestUnstartedService(t *testing.T) {
	s := New(Options{Self: newSelf(t, "Idle", 50092).get})
	s.AnnounceNow()
	s.Refresh()
	s.SetManual([]string{"10.0.0.9", "printer.local"})
	if got := s.ManualAddrs(); !slices.Equal(got, []string{"10.0.0.9:47474"}) {
		t.Fatalf("ManualAddrs = %v", got)
	}
	if len(s.Peers()) != 0 || s.Scan(context.Background()) != 0 {
		t.Fatal("unexpected peers or scan result")
	}
	if _, ok := s.Lookup(testID(1)); ok {
		t.Fatal("Lookup found a peer")
	}
	if st := s.Stats(); st.UDPPort != 0 || st.Interfaces == nil {
		t.Fatalf("stats %+v", st)
	}
	_ = s.Close()
	s.AnnounceNow()
	s.Refresh()
	s.Learn(devInfo(testID(2), "Late", 4000), "10.0.0.3")
	s.SetManual([]string{"10.0.0.4"})
	if _, err := s.AddManual(context.Background(), "10.0.0.5"); err == nil {
		t.Fatal("AddManual after Close succeeded")
	}
	if len(s.Peers()) != 0 {
		t.Fatal("peers after Close")
	}
}

// TestStartupQueryWaitsForValidSelf: while Self().Port is still 0 nothing is
// announced; the first announcement that can be sent is the startup query.
func TestStartupQueryWaitsForValidSelf(t *testing.T) {
	logs := newLogSink(t)
	c := listenLoopback(t)
	self := newSelf(t, "Late Server", 0)
	opts := loopbackOptions(freeUDPPort(t), self, logs, c.LocalAddr().String())
	opts.Interval = time.Hour
	s := startService(t, opts)
	if a, _, ok := readAnnouncement(t, c, 200*time.Millisecond); ok {
		t.Fatalf("announced incomplete info: %+v", a)
	}
	d := self.get()
	d.Port = 50093
	self.v.Store(&d)
	s.AnnounceNow()
	if a, _, ok := readAnnouncement(t, c, time.Second); !ok || !a.Query || a.Device.Port != 50093 {
		t.Fatalf("first announcement = %+v (ok=%v), want the startup query", a, ok)
	}
	s.AnnounceNow()
	if a, _, ok := readAnnouncement(t, c, time.Second); !ok || a.Query {
		t.Fatalf("second announcement = %+v (ok=%v), want a plain announcement", a, ok)
	}
	if !strings.Contains(logs.String(), "not announcing") {
		t.Errorf("incomplete own info was not logged")
	}
}

// TestDatagramsBeforeStart: datagrams handled before Start (no socket) are
// recorded and the reply to a query is silently skipped. A genuine bye needs no
// particular source address: its signature proves who sent it.
func TestDatagramsBeforeStart(t *testing.T) {
	s := tableService(t, newSelf(t, "Me", 50094))
	peer := newTestPeer(t, "Lan", 47474, "192.168.1.40", "10.9.9.9")
	now := time.Now()
	s.handleDatagram(peer.datagram(t, protocol.AnnounceHello, true), netip.MustParseAddrPort("192.168.1.40:47474"), now)
	if p, ok := s.Lookup(peer.id); !ok || p.Info != peer.info || !slices.Equal(p.Addrs, []string{"192.168.1.40:47474"}) {
		t.Fatalf("announcement not recorded: %+v (ok=%v)", p, ok)
	}
	s.handleDatagram(peer.datagram(t, protocol.AnnounceBye, false), netip.MustParseAddrPort("10.9.9.9:5555"), now)
	if _, ok := s.Lookup(peer.id); ok {
		t.Fatal("a genuine bye from another of the device's addresses was ignored")
	}
	if st := s.Stats(); st.SendErrors != 0 || st.Sent != 0 || st.Received != 2 || st.Invalid != 0 {
		t.Fatalf("stats %+v", st)
	}
}

// TestSendErrorAccounting: failures are counted, remembered and logged once per
// minute per destination; multicast failures schedule an interface re-check.
func TestSendErrorAccounting(t *testing.T) {
	logs := newLogSink(t)
	s := New(Options{Self: newSelf(t, "Me", 50096).get, Logf: logs.logf})
	defer s.Close()
	d := dest{
		addr: netip.AddrPortFrom(multicastGroup, protocol.DefaultPort),
		kind: destMulticast,
		ifi:  &net.Interface{Name: "en9"},
	}
	for range 3 {
		s.recordSend(d, fmt.Errorf("sendto: no route to host"))
	}
	st := s.Stats()
	if st.SendErrors != 3 || st.LastError != "239.255.74.74:47474 via en9: sendto: no route to host" {
		t.Fatalf("stats %+v", st)
	}
	if !s.needRescan.Load() {
		t.Error("multicast failure did not schedule a re-check")
	}
	if n := strings.Count(logs.String(), "send to 239.255.74.74:47474 via en9 failed"); n != 1 {
		t.Errorf("logged %d times, want 1:\n%s", n, logs)
	}
	s.recordSend(d, nil)
	if s.Stats().Sent != 1 {
		t.Error("success not counted")
	}
}
