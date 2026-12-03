package discovery

import (
	"context"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"chimeralink/internal/protocol"
)

// probedService starts a loopback-only service with a fake prober and a short
// ProbeInterval (devices go offline 250 ms after their last successful probe).
func probedService(t *testing.T, fp *fakeProber, onChange func()) (*Service, *selfInfo) {
	t.Helper()
	logs := newLogSink(t)
	self := newSelf(t, "Self", 50100)
	opts := loopbackOptions(freeUDPPort(t), self, logs)
	opts.Interval = time.Hour
	opts.Probe = fp.probe
	opts.ProbeInterval = 100 * time.Millisecond
	opts.OnChange = onChange
	return startService(t, opts), self
}

func TestManualPeers(t *testing.T) {
	fp := newFakeProber()
	var mu sync.Mutex
	var notified []time.Time
	s, _ := probedService(t, fp, func() {
		mu.Lock()
		notified = append(notified, time.Now())
		mu.Unlock()
	})
	ctx := context.Background()

	const addr = "10.1.2.3:4000"
	dev := devInfo(testID(0x10), "Manual Mac", 4000)
	fp.set(addr, dev, false)

	// Unreachable: error returned, address remembered.
	if _, err := s.AddManual(ctx, " 10.1.2.3:4000 "); err == nil || !strings.Contains(err.Error(), addr) {
		t.Fatalf("AddManual(unreachable) err = %v", err)
	}
	if got := s.ManualAddrs(); !slices.Equal(got, []string{addr}) {
		t.Fatalf("ManualAddrs = %v", got)
	}
	if len(s.Peers()) != 0 {
		t.Fatalf("unreachable manual peer is online")
	}

	// Comes online by itself once it answers.
	fp.setUp(addr, true)
	waitFor(t, 2*time.Second, "manual peer online", func() bool {
		p, ok := s.Lookup(dev.ID)
		return ok && p.Source == SourceManual && slices.Equal(p.Addrs, []string{addr}) && p.Info == dev
	})

	// Goes offline after 2.5 × ProbeInterval without success; stays remembered.
	fp.setUp(addr, false)
	waitFor(t, 2*time.Second, "manual peer offline", func() bool { return len(s.Peers()) == 0 })
	if got := s.ManualAddrs(); !slices.Equal(got, []string{addr}) {
		t.Fatalf("ManualAddrs after going offline = %v", got)
	}

	// AddManual of a reachable address returns the peer at once.
	fp.setUp(addr, true)
	p, err := s.AddManual(ctx, "10.1.2.3:4000")
	if err != nil || p.Info.ID != dev.ID || p.Source != SourceManual {
		t.Fatalf("AddManual = %+v, %v", p, err)
	}
	if got := s.ManualAddrs(); !slices.Equal(got, []string{addr}) {
		t.Fatalf("ManualAddrs after re-adding = %v", got)
	}

	// RemoveManual forgets it and takes the device offline immediately.
	s.RemoveManual("10.1.2.3:4000")
	if len(s.Peers()) != 0 || len(s.ManualAddrs()) != 0 {
		t.Fatalf("after RemoveManual: peers %v manual %v", s.Peers(), s.ManualAddrs())
	}

	// SetManual replaces the set; entries are normalised, deduped and probed.
	a2 := "10.1.2.4:4000"
	a3 := "10.1.2.5:" + strconv.Itoa(s.opts.Port) // default port
	fp.set(a2, devInfo(testID(0x11), "Two", 4000), true)
	fp.set(a3, devInfo(testID(0x12), "Three", s.opts.Port), true)
	s.SetManual([]string{"10.1.2.4:4000", "10.1.2.5", "not an address!", "10.1.2.4:4000", "[::1]:5"})
	if got := s.ManualAddrs(); !slices.Equal(got, []string{a2, a3}) {
		t.Fatalf("ManualAddrs after SetManual = %v", got)
	}
	waitFor(t, 2*time.Second, "SetManual peers online", func() bool { return len(s.Peers()) == 2 })
	if got := peerNames(s.Peers()); !slices.Equal(got, []string{"Three", "Two"}) {
		t.Errorf("peers = %v", got)
	}
	s.SetManual(nil)
	if len(s.Peers()) != 0 || len(s.ManualAddrs()) != 0 {
		t.Fatalf("after SetManual(nil): peers %v manual %v", s.Peers(), s.ManualAddrs())
	}

	// OnChange fired (at least for "online" and "offline") and was throttled to
	// one call per 200 ms; quick add/remove sequences are coalesced, and a burst
	// that ends in the last notified state causes no call at all.
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(notified) < 2 {
		t.Errorf("OnChange called %d times, want ≥ 2", len(notified))
	}
	for i := 1; i < len(notified); i++ {
		if gap := notified[i].Sub(notified[i-1]); gap < 190*time.Millisecond {
			t.Errorf("OnChange calls %d and %d only %v apart", i-1, i, gap)
		}
	}
}

func TestAddManualRejectsSelfAndBadInput(t *testing.T) {
	fp := newFakeProber()
	s, self := probedService(t, fp, nil)
	fp.set("10.9.9.9:4000", self.get(), true)
	if _, err := s.AddManual(context.Background(), "10.9.9.9:4000"); err == nil || !strings.Contains(err.Error(), "this device") {
		t.Fatalf("AddManual(self) err = %v", err)
	}
	for _, bad := range []string{"", "::1", "10.0.0.1:0", "bad host name"} {
		if _, err := s.AddManual(context.Background(), bad); err == nil {
			t.Errorf("AddManual(%q) succeeded", bad)
		}
	}
	if got := s.ManualAddrs(); len(got) != 0 {
		t.Fatalf("ManualAddrs = %v", got)
	}
}

func TestLearn(t *testing.T) {
	fp := newFakeProber()
	s, self := probedService(t, fp, nil)
	dev := devInfo(testID(0x30), "Learned PC", 47474)
	const addr = "192.168.9.9:47474"
	fp.set(addr, dev, true)

	s.Learn(dev, "192.168.9.9")
	p, ok := s.Lookup(dev.ID)
	if !ok || p.Source != SourceLearned || !slices.Equal(p.Addrs, []string{addr}) || p.Info != dev {
		t.Fatalf("after Learn: %+v (ok=%v)", p, ok)
	}
	// Re-probed while it answers...
	time.Sleep(500 * time.Millisecond)
	if _, ok := s.Lookup(dev.ID); !ok {
		t.Fatalf("learned peer went offline although probes succeed")
	}
	// ...and dropped once it stops answering.
	fp.setUp(addr, false)
	waitFor(t, 2*time.Second, "learned peer offline", func() bool { return len(s.Peers()) == 0 })

	// Ignored: own ID, invalid info, IPv6 or unusable remote addresses.
	bad := dev
	bad.ID = "not-an-id"
	s.Learn(self.get(), "192.168.9.10")
	s.Learn(bad, "192.168.9.11")
	s.Learn(devInfo(testID(0x31), "V6", 47474), "fe80::1")
	s.Learn(devInfo(testID(0x32), "Zero", 47474), "0.0.0.0")
	if len(s.Peers()) != 0 {
		t.Fatalf("unexpected peers %v", s.Peers())
	}
	// IPv4-mapped IPv6 with port is accepted.
	mapped := devInfo(testID(0x33), "Mapped", 47474)
	fp.set("192.168.9.12:47474", mapped, true)
	s.Learn(mapped, "[::ffff:192.168.9.12]:51234")
	if p, ok := s.Lookup(mapped.ID); !ok || !slices.Equal(p.Addrs, []string{"192.168.9.12:47474"}) {
		t.Fatalf("mapped Learn: %+v (ok=%v)", p, ok)
	}
}

// fakeIfaces returns a fixed interface list for scan tests.
func fakeIfaces() []ifaceAddrs {
	flags := net.FlagUp | net.FlagRunning | net.FlagBroadcast | net.FlagMulticast
	return []ifaceAddrs{
		{ifi: net.Interface{Name: "eth9", Index: 99, Flags: flags}, prefixes: []netip.Prefix{netip.MustParsePrefix("192.168.77.10/29")}},
		{ifi: net.Interface{Name: "cgnat0", Index: 98, Flags: flags}, prefixes: []netip.Prefix{netip.MustParsePrefix("100.64.1.2/24")}},
		{ifi: net.Interface{Name: "big0", Index: 97, Flags: flags}, prefixes: []netip.Prefix{netip.MustParsePrefix("10.0.0.2/16")}},
	}
}

func TestScan(t *testing.T) {
	logs := newLogSink(t)
	fp := newFakeProber()
	self := newSelf(t, "Self", 47999)
	s := New(Options{Port: 47999, Self: self.get, Signer: self.priv, Probe: fp.probe, NoAutoScan: true, Logf: logs.logf})
	t.Cleanup(func() { _ = s.Close() })
	s.listIfaces = fakeIfaces

	dev := devInfo(testID(0x20), "Scanned PC", 47999)
	fp.set("192.168.77.12:47999", dev, true)
	fp.set("192.168.77.13:47999", self.get(), true) // ourselves under another address

	// Concurrent scans share one run.
	gate := make(chan struct{})
	fp.setGate(gate)
	r1, r2 := s.joinScan(), s.joinScan()
	if r1 == nil || r1 != r2 {
		t.Fatalf("concurrent scans not shared: %p %p", r1, r2)
	}
	if !s.Stats().ScanRunning {
		t.Fatalf("ScanRunning = false during a scan")
	}
	short, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if n := s.Scan(short); n != 0 { // gives up waiting, joins the same run
		t.Fatalf("Scan(short ctx) = %d", n)
	}
	close(gate)
	fp.setGate(nil)
	<-r1.done
	if n := r1.found.Load(); n != 1 {
		t.Fatalf("found %d devices, want 1", n)
	}
	want := map[string]int{
		"192.168.77.9:47999": 1, "192.168.77.11:47999": 1, "192.168.77.12:47999": 1,
		"192.168.77.13:47999": 1, "192.168.77.14:47999": 1,
	}
	if got := fp.callCounts(); !maps.Equal(got, want) {
		t.Fatalf("probed %v, want %v", got, want)
	}
	st := s.Stats()
	if st.ScanRunning || st.ScanFound != 1 || st.LastScan.IsZero() {
		t.Fatalf("stats after scan: %+v", st)
	}
	p, ok := s.Lookup(dev.ID)
	if !ok || p.Source != SourceScan || !slices.Equal(p.Addrs, []string{"192.168.77.12:47999"}) {
		t.Fatalf("scanned peer: %+v (ok=%v)", p, ok)
	}

	// A new call starts a new scan and blocks until it is done.
	if n := s.Scan(context.Background()); n != 1 {
		t.Fatalf("Scan = %d, want 1", n)
	}
	_ = s.Close()
	if n := s.Scan(context.Background()); n != 0 {
		t.Fatalf("Scan after Close = %d", n)
	}
}

// TestRefreshScans: Refresh starts a background scan even with NoAutoScan.
func TestRefreshScans(t *testing.T) {
	logs := newLogSink(t)
	fp := newFakeProber()
	self := newSelf(t, "Self", 50101)
	opts := loopbackOptions(freeUDPPort(t), self, logs)
	opts.Probe = fp.probe
	s := New(opts)
	s.listIfaces = fakeIfaces // with NoMulticast/NoBroadcast nothing is sent to them
	if err := s.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	dev := devInfo(testID(0x21), "Found", opts.Port)
	fp.set("192.168.77.14:"+strconv.Itoa(opts.Port), dev, true)
	s.Refresh()
	waitFor(t, 3*time.Second, "refresh scan", func() bool {
		st := s.Stats()
		return !st.LastScan.IsZero() && !st.ScanRunning && st.ScanFound == 1
	})
	if _, ok := s.Lookup(dev.ID); !ok {
		t.Fatalf("scanned device not online")
	}
}

// TestProbeInfoIsSanitized: probe results go through the same validation as
// datagrams.
func TestProbeInfoIsSanitized(t *testing.T) {
	fp := newFakeProber()
	s, _ := probedService(t, fp, nil)
	bad := devInfo(testID(0x40), "x", 4000)
	bad.Protocol = 7
	fp.set("10.4.4.4:4000", bad, true)
	if _, err := s.AddManual(context.Background(), "10.4.4.4:4000"); err == nil {
		t.Fatalf("AddManual accepted a device with protocol %d", bad.Protocol)
	}
	odd := devInfo(testID(0x41), "\u202eSneaky\tName ", 4000)
	odd.Platform = "beos"
	fp.set("10.4.4.5:4000", odd, true)
	p, err := s.AddManual(context.Background(), "10.4.4.5:4000")
	if err != nil {
		t.Fatalf("AddManual: %v", err)
	}
	if p.Info.Name != "Sneaky Name" || p.Info.Platform != protocol.PlatformOther {
		t.Fatalf("info not sanitized: %+v", p.Info)
	}
}

// TestOnChangeThrottle: the first change is reported at once, changes during the
// following 200 ms are coalesced into one call, and unchanged state is silent.
func TestOnChangeThrottle(t *testing.T) {
	logs := newLogSink(t)
	calls := make(chan time.Time, 16)
	self := newSelf(t, "Self", 50102)
	opts := loopbackOptions(freeUDPPort(t), self, logs)
	opts.Interval = time.Hour
	opts.ProbeInterval = time.Hour
	opts.Probe = newFakeProber().probe
	opts.OnChange = func() { calls <- time.Now() }
	s := startService(t, opts)

	next := func(what string, within time.Duration) time.Time {
		t.Helper()
		select {
		case at := <-calls:
			return at
		case <-time.After(within):
			t.Fatalf("no OnChange for %s", what)
		}
		return time.Time{}
	}
	start := time.Now()
	s.Learn(devInfo(testID(0x50), "One", 4000), "10.5.0.1")
	first := next("first change", time.Second)
	if d := first.Sub(start); d > 150*time.Millisecond {
		t.Errorf("first change reported after %v", d)
	}
	s.Learn(devInfo(testID(0x51), "Two", 4000), "10.5.0.2")
	s.Learn(devInfo(testID(0x52), "Three", 4000), "10.5.0.3")
	second := next("coalesced changes", time.Second)
	if gap := second.Sub(first); gap < 190*time.Millisecond {
		t.Errorf("second call only %v after the first", gap)
	}
	if n := len(s.Peers()); n != 3 {
		t.Fatalf("peers = %d", n)
	}
	// Re-learning the same devices changes nothing visible.
	s.Learn(devInfo(testID(0x51), "Two", 4000), "10.5.0.2")
	select {
	case <-calls:
		t.Errorf("OnChange without a visible change")
	case <-time.After(400 * time.Millisecond):
	}
}

// TestAutoScan: scans start shortly after Start, repeat (rate-limited) while no
// peer is online, and stop once one is.
func TestAutoScan(t *testing.T) {
	logs := newLogSink(t)
	fp := newFakeProber()
	opts := loopbackOptions(freeUDPPort(t), newSelf(t, "Self", 50103), logs)
	opts.Interval = time.Hour
	opts.ProbeInterval = time.Hour
	opts.Probe = fp.probe
	opts.NoAutoScan = false
	s := New(opts)
	s.listIfaces = fakeIfaces
	s.autoScanDelay, s.autoScanEvery, s.autoScanCheck = 50*time.Millisecond, 300*time.Millisecond, 20*time.Millisecond
	if err := s.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	waitFor(t, time.Second, "first auto-scan", func() bool { return !s.Stats().LastScan.IsZero() })
	empty := "192.168.77.9:" + strconv.Itoa(opts.Port)
	time.Sleep(700 * time.Millisecond)
	if n := fp.callCounts()[empty]; n < 2 || n > 5 {
		t.Fatalf("%d scans in ~750 ms, want 2-5 (every 300 ms while empty)", n)
	}

	dev := devInfo(testID(0x60), "Late PC", opts.Port)
	fp.set("192.168.77.11:"+strconv.Itoa(opts.Port), dev, true)
	waitFor(t, 2*time.Second, "device found by auto-scan", func() bool {
		p, ok := s.Lookup(dev.ID)
		return ok && p.Source == SourceScan
	})
	waitFor(t, time.Second, "scan to finish", func() bool { return !s.Stats().ScanRunning })
	n1 := fp.callCounts()[empty]
	time.Sleep(700 * time.Millisecond)
	if n2 := fp.callCounts()[empty]; n2 != n1 {
		t.Fatalf("auto-scan continued while a peer is online (%d -> %d scans)", n1, n2)
	}
}

// TestSetManualResolvesHostnames: hostnames given to SetManual before Start are
// resolved in the background after Start.
func TestSetManualResolvesHostnames(t *testing.T) {
	logs := newLogSink(t)
	fp := newFakeProber()
	dev := devInfo(testID(0x61), "Named", 4000)
	fp.set("127.0.0.1:4000", dev, true)
	opts := loopbackOptions(freeUDPPort(t), newSelf(t, "Self", 50104), logs)
	opts.Interval = time.Hour
	opts.Probe = fp.probe
	s := New(opts)
	s.SetManual([]string{"localhost:4000", "10.0.0.1:4000"})
	if got := s.ManualAddrs(); !slices.Equal(got, []string{"10.0.0.1:4000"}) {
		t.Fatalf("ManualAddrs before Start = %v", got)
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	waitFor(t, 4*time.Second, "hostname resolved and probed", func() bool {
		_, ok := s.Lookup(dev.ID)
		return ok && slices.Contains(s.ManualAddrs(), "127.0.0.1:4000")
	})
	s.RemoveManual("127.0.0.1:4000")
	if _, ok := s.Lookup(dev.ID); ok {
		t.Fatal("device still online after RemoveManual")
	}
}
