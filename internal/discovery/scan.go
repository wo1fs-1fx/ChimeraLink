package discovery

import (
	"context"
	"encoding/binary"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"chimeralink/internal/protocol"
)

// scanRun is one subnet scan shared by every concurrent Scan caller.
type scanRun struct {
	done  chan struct{} // closed when the scan finished
	found atomic.Int64  // devices found so far
}

// Scan probes every host of each local private IPv4 subnet (/22 to /30) on the peer
// port and returns the number of devices found. Blocks until done or ctx ends.
// Concurrent calls share one running scan. The scan itself is bound to the
// service lifetime, not to ctx: a caller that stops waiting gets the count so far
// and the scan completes in the background.
func (s *Service) Scan(ctx context.Context) int {
	if ctx == nil {
		ctx = context.Background()
	}
	run := s.joinScan()
	if run == nil {
		return 0
	}
	select {
	case <-run.done:
	case <-ctx.Done():
	}
	return int(run.found.Load())
}

// joinScan returns the running scan or starts one (nil if impossible).
func (s *Service) joinScan() *scanRun {
	if s.opts.Probe == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	if s.scan != nil {
		return s.scan
	}
	run := &scanRun{done: make(chan struct{})}
	s.scan = run
	s.scanStarted = time.Now()
	s.wg.Go(func() { s.runScan(run) })
	return run
}

// runScan probes all candidate hosts with scanWorkers workers.
func (s *Service) runScan(run *scanRun) {
	defer func() {
		s.mu.Lock()
		s.scan = nil
		s.lastScan = time.Now()
		s.scanFound = int(run.found.Load())
		s.mu.Unlock()
		close(run.done)
	}()
	hosts := scanHosts(s.listIfaces(), s.opts.Port)
	if len(hosts) == 0 {
		return
	}
	s.logf("discovery: scanning %d addresses", len(hosts))
	jobs := make(chan netip.AddrPort)
	var wg sync.WaitGroup
	for range min(scanWorkers, len(hosts)) {
		wg.Go(func() {
			for ap := range jobs {
				addr := ap.String()
				info, err := s.probe(s.ctx, addr, scanProbeTimeout)
				if err == nil && s.applyScanHit(addr, info) {
					run.found.Add(1)
				}
			}
		})
	}
feed:
	for _, h := range hosts {
		select {
		case jobs <- h:
		case <-s.ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	s.logf("discovery: scan finished, %d device(s) found", run.found.Load())
}

// applyScanHit records a device found by the scan and keeps its address as a scan
// target (re-probed every ProbeInterval). It reports whether a device was recorded.
func (s *Service) applyScanHit(addr string, info protocol.DeviceInfo) bool {
	if info.ID == s.selfID() {
		return false
	}
	now := time.Now()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false
	}
	t := s.targets[addr]
	if t == nil && len(s.targets)-len(s.manual) < maxAuto {
		t = &target{addr: addr, source: SourceScan}
		s.targets[addr] = t
	}
	source := SourceScan
	if t != nil {
		t.id, t.lastOK, t.lastErr = info.ID, now, ""
		source = t.source
	}
	p, adm := s.observeTCPLocked(info, addr, source, now)
	s.mu.Unlock()
	s.logAdmission(adm, netip.Addr{})
	return p != nil
}

// autoScanLoop scans ~3 s after Start when no peer is online, then at most every
// 2 minutes while the peer table stays empty.
func (s *Service) autoScanLoop() {
	if !sleepCtx(s.ctx, s.autoScanDelay) {
		return
	}
	for {
		if s.shouldAutoScan(time.Now()) {
			s.Scan(s.ctx)
		}
		if !sleepCtx(s.ctx, s.autoScanCheck) {
			return
		}
	}
}

func (s *Service) shouldAutoScan(now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.scan != nil || (!s.scanStarted.IsZero() && now.Sub(s.scanStarted) < s.autoScanEvery) {
		return false
	}
	for _, p := range s.peers {
		if s.onlineLocked(p, now) {
			return false
		}
	}
	return true
}

// scanHosts lists the host addresses (with port) of every scannable local subnet,
// without our own addresses and without duplicates.
func scanHosts(list []ifaceAddrs, port int) []netip.AddrPort {
	own := make(map[netip.Addr]bool)
	for _, ia := range list {
		for _, p := range ia.prefixes {
			own[p.Addr()] = true
		}
	}
	seen := make(map[netip.Addr]bool)
	var out []netip.AddrPort
	for _, ia := range list {
		for _, p := range ia.prefixes {
			if !scannable(p) {
				continue
			}
			for _, a := range hostAddrs(p) {
				if own[a] || seen[a] {
					continue
				}
				seen[a] = true
				out = append(out, netip.AddrPortFrom(a, uint16(port)))
			}
		}
	}
	return out
}

// scannable reports whether p is a private (RFC 1918) IPv4 subnet of /22 to /30.
// 100.64/10 (carrier-grade NAT, also used by VPNs) is deliberately excluded.
func scannable(p netip.Prefix) bool {
	a := p.Addr()
	return a.Is4() && a.IsPrivate() && p.Bits() >= 22 && p.Bits() <= 30
}

// hostAddrs returns the usable host addresses of an IPv4 subnet (network and
// broadcast addresses excluded). Only /16 to /30 prefixes are expanded.
func hostAddrs(p netip.Prefix) []netip.Addr {
	if !p.Addr().Is4() || p.Bits() < 16 || p.Bits() > 30 {
		return nil
	}
	base := p.Masked().Addr().As4()
	start := binary.BigEndian.Uint32(base[:])
	size := uint32(1) << (32 - p.Bits())
	out := make([]netip.Addr, 0, size-2)
	for i := uint32(1); i < size-1; i++ {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], start+i)
		out = append(out, netip.AddrFrom4(b))
	}
	return out
}
