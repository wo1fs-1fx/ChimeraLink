package discovery

// Tests of the per-source limit on new devices (docs/SPEC.md §2.2):
// it applies only to devices that UDP datagrams introduce and that the table
// doesn't remember; devices remembered within the hour and devices introduced
// over TLS are exempt, so spoofed introductions cannot lock a real device out.

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	"chimeralink/internal/protocol"
)

// TestRememberedDevicesAreNotCharged: a host that spoofs made-up devices from an
// untrusted device's own address uses up that address's allowance, yet the device
// comes back with its next announcement after a bye or after it expired (it is
// remembered for tsMemoryFor), without using any of the allowance. A device the
// table has never seen is still limited over UDP, but it can be added by address:
// manual addresses, Learn and scan hits are never charged. Once a device has been
// away for longer than tsMemoryFor it counts as new again.
func TestRememberedDevicesAreNotCharged(t *testing.T) {
	logs := newLogSink(t)
	fp := newFakeProber()
	self := newSelf(t, "ubuntu", 50344)
	s := New(Options{Self: self.get, Signer: self.priv, Loopback: true, Logf: logs.logf, Probe: fp.probe})
	t.Cleanup(func() { _ = s.Close() })
	const uIP = "192.168.1.20"
	ip := netip.MustParseAddr(uIP)
	src := ap(uIP + ":47474")
	has := func(id string) bool { _, ok := entry(s, id); return ok }
	charged := func(now time.Time) int {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.newIDs.window(ip, now))
	}
	fakes := 0
	spoof := func(n int, at time.Time) (admitted int) {
		t.Helper()
		for range n {
			f := newTestPeer(t, fmt.Sprintf("Printer %d", fakes), 9100, uIP)
			fakes++
			s.handleDatagram(f.datagram(t, protocol.AnnounceHello, false), src, at)
			if has(f.id) {
				admitted++
			}
		}
		return admitted
	}

	u := newTestPeer(t, "Laptop U", 47474, uIP)
	t0 := time.Now()
	s.handleDatagram(u.datagram(t, protocol.AnnounceHello, false), src, t0)
	if !has(u.id) || charged(t0) != 1 {
		t.Fatalf("U listed %v, %d introductions charged to its address", has(u.id), charged(t0))
	}

	// U restarts (bye); the attacker uses up the rest of its address's allowance.
	s.handleDatagram(u.datagram(t, protocol.AnnounceBye, false), src, t0.Add(time.Second))
	if has(u.id) {
		t.Fatal("bye ignored")
	}
	if got := spoof(newIDsPerSource, t0.Add(2*time.Second)); got != newIDsPerSource-1 {
		t.Fatalf("%d made-up devices admitted, want %d", got, newIDsPerSource-1)
	}
	// U comes back at once and is not charged.
	t1 := t0.Add(3 * time.Second)
	s.handleDatagram(u.datagram(t, protocol.AnnounceHello, true), src, t1)
	if !has(u.id) {
		t.Fatal("U did not come back after its bye")
	}
	if n := charged(t1); n != newIDsPerSource {
		t.Fatalf("%d introductions charged after U came back, want %d (U's return is free)", n, newIDsPerSource)
	}

	// U sleeps and expires from the table; the attacker keeps going; U wakes up.
	t2 := t1.Add(s.opts.Expiry + time.Second)
	s.expire(t2)
	if has(u.id) {
		t.Fatal("U did not expire")
	}
	if got := spoof(4, t2); got != 0 {
		t.Fatalf("%d made-up devices admitted beyond the allowance", got)
	}
	s.handleDatagram(u.datagram(t, protocol.AnnounceHello, false), src, t2.Add(time.Second))
	if !has(u.id) {
		t.Fatal("U did not come back after it expired")
	}

	// A device that was never here is limited over UDP while the allowance is used up...
	n := newTestPeer(t, "New Laptop", 47474, uIP)
	t3 := t2.Add(2 * time.Second)
	s.handleDatagram(n.datagram(t, protocol.AnnounceHello, true), src, t3)
	if has(n.id) {
		t.Fatal("a new device was admitted beyond its address's allowance")
	}
	// ...but adding it by address works: TLS introductions are never charged.
	fp.set(uIP+":47474", n.info, true)
	if p, err := s.AddManual(context.Background(), uIP); err != nil || p.Info.ID != n.id {
		t.Fatalf("AddManual of a new device behind a used-up address: %+v, %v", p, err)
	}
	learned := devInfo(testID(0x5001), "Learned PC", 4000)
	s.Learn(learned, uIP)
	scanned := devInfo(testID(0x5002), "Scanned PC", 4001)
	if !s.applyScanHit(uIP+":4001", scanned) {
		t.Fatal("scan hit refused")
	}
	if !has(n.id) || !has(learned.ID) || !has(scanned.ID) {
		t.Fatalf("TLS introductions: manual %v, learned %v, scanned %v", has(n.id), has(learned.ID), has(scanned.ID))
	}
	if c := charged(t3); c != newIDsPerSource {
		t.Fatalf("%d introductions charged, want %d (TLS introductions are free)", c, newIDsPerSource)
	}

	// The memory lasts tsMemoryFor: a device away for longer is new again.
	tBye := t3.Add(time.Second)
	s.handleDatagram(u.datagram(t, protocol.AnnounceBye, false), src, tBye)
	later := tBye.Add(tsMemoryFor + time.Minute)
	s.expire(later)
	if _, _, ok := remembered(s, u.id); ok {
		t.Fatal("U is still remembered after tsMemoryFor")
	}
	if got := spoof(newIDsPerSource, later); got != newIDsPerSource {
		t.Fatalf("%d made-up devices admitted in a new window, want %d", got, newIDsPerSource)
	}
	s.handleDatagram(u.datagram(t, protocol.AnnounceHello, false), src, later.Add(time.Second))
	if has(u.id) {
		t.Fatal("a device away for longer than tsMemoryFor was not charged")
	}

	const line = "discovery: too many new devices announced from 192.168.1.20 within a minute (the address may be spoofed); ignoring more of them for now"
	if got := strings.Count(logs.String(), "too many new devices"); got != 1 || !strings.Contains(logs.String(), line) {
		t.Errorf("logged %d times, want once:\n%s", got, logs)
	}
}

// TestKeptDevicesAreNeverCharged: a trusted device (Options.Keep) that the table
// has never seen is admitted from an address whose allowance is used up, and its
// introduction is not charged.
func TestKeptDevicesAreNeverCharged(t *testing.T) {
	var keep keepSet
	s := keptService(t, newSelf(t, "ubuntu", 50345), &keep, newLogSink(t))
	const vIP = "192.168.1.30"
	src := ap(vIP + ":47474")
	t0 := time.Now()
	for i := range newIDsPerSource {
		f := newTestPeer(t, fmt.Sprintf("Printer %d", i), 9100, vIP)
		s.handleDatagram(f.datagram(t, protocol.AnnounceHello, false), src, t0)
	}
	v := newTestPeer(t, "MacBook Pro", 50001, vIP)
	keep.add(v.id)
	s.handleDatagram(v.datagram(t, protocol.AnnounceHello, true), src, t0.Add(time.Second))
	if _, ok := entry(s, v.id); !ok {
		t.Fatal("a trusted device was limited")
	}
	s.mu.Lock()
	n := len(s.newIDs.window(netip.MustParseAddr(vIP), t0.Add(time.Second)))
	s.mu.Unlock()
	if n != newIDsPerSource {
		t.Fatalf("%d introductions charged, want %d", n, newIDsPerSource)
	}
}

// TestNewIDsRefusalLoggedOncePerMinute: the refusal is logged at most once a
// minute in all (a spoofing host can make it happen for any number of
// addresses), naming the first address it happened for.
func TestNewIDsRefusalLoggedOncePerMinute(t *testing.T) {
	logs := newLogSink(t)
	self := newSelf(t, "ubuntu", 50346)
	s := New(Options{Self: self.get, Signer: self.priv, Loopback: true, Logf: logs.logf})
	t.Cleanup(func() { _ = s.Close() })
	t0 := time.Now()
	for k, ip := range []string{"192.168.1.40", "192.168.1.41", "192.168.1.42"} {
		for i := range newIDsPerSource + 2 {
			f := newTestPeer(t, fmt.Sprintf("Printer %d-%d", k, i), 9100, ip)
			s.handleDatagram(f.datagram(t, protocol.AnnounceHello, false), ap(ip+":47474"), t0)
		}
	}
	if _, _, ignored := counters(s); ignored != 6 {
		t.Fatalf("%d datagrams ignored, want 6", ignored)
	}
	want := "discovery: too many new devices announced from 192.168.1.40 within a minute (the address may be spoofed); ignoring more of them for now"
	if got := logs.String(); got != want {
		t.Fatalf("log:\n%s\nwant:\n%s", got, want)
	}
}

// TestSpoofedIntroductionsCannotLockOutUntrustedDevice: the per-source limit on new
// devices is charged to the packet source IP, which a LAN host can spoof (its fake
// devices list that IP in their signed addrs). Sixteen fresh-key announcements "from"
// an untrusted device's own address use up that address's allowance, yet the real
// device comes back after a bye, sleep or eviction, or can at least be added by
// address (TLS-confirmed: Learn/AddManual/probe), however often the host repeats this.
func TestSpoofedIntroductionsCannotLockOutUntrustedDevice(t *testing.T) {
	logs := newLogSink(t)
	var keep keepSet
	s := keptService(t, newSelf(t, "ubuntu", 50340), &keep, logs)
	const uIP = "192.168.1.20"
	src := ap(uIP + ":47474")
	u := newTestPeer(t, "Laptop U", 47474, uIP)
	t0 := time.Now()
	s.handleDatagram(u.datagram(t, protocol.AnnounceHello, false), src, t0)
	if _, ok := entry(s, u.id); !ok {
		t.Fatal("U not listed at the start")
	}
	// U restarts: its bye removes it.
	s.handleDatagram(u.datagram(t, protocol.AnnounceBye, false), src, t0.Add(time.Second))
	// The attacker announces 16 made-up devices "from" U's address.
	for i := range newIDsPerSource {
		fake := newTestPeer(t, fmt.Sprintf("Printer %d", i), 9100, uIP)
		s.handleDatagram(fake.datagram(t, protocol.AnnounceHello, false), src, t0.Add(2*time.Second))
	}
	// U comes back and announces every 5 s for 50 s.
	back := 0
	for k := range 10 {
		now := t0.Add(time.Duration(5+5*k) * time.Second)
		s.handleDatagram(u.datagram(t, protocol.AnnounceHello, true), src, now)
		if _, ok := entry(s, u.id); ok {
			back++
		}
	}
	// The user adds it by address (what AddManual/send --to <ip> end in).
	s.Learn(u.info, uIP)
	_, learned := entry(s, u.id)
	t.Logf("U listed after %d of 10 announcements; added by address: %v", back, learned)
	if back == 0 && !learned {
		t.Errorf("an untrusted device stays out of the device list (and can't be added by address) because 16 spoofed announcements used up its own address's allowance; log:\n%s", logs)
	}
}
