package discovery

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"chimeralink/internal/protocol"
)

var (
	errSelfAddr  = errors.New("this address belongs to this device")
	errForgotten = errors.New("the address was removed while it was being checked")
	errTableFull = errors.New("ChimeraLink already lists as many devices as it can")
)

// target is an address that is probed over HTTPS every ProbeInterval: a manual
// address (kept until removed), or an address learned from an authenticated offer
// or found by a scan (forgotten once it fails for 2.5 × ProbeInterval).
type target struct {
	addr    string
	source  string    // SourceManual, SourceLearned or SourceScan
	id      string    // device found at addr by the last successful probe
	lastOK  time.Time // last successful probe or contact
	lastErr string
	busy    bool // a probe-loop probe is in flight
}

// AddManual normalises addr ("ip" or "ip:port"; hostnames are resolved to IPv4),
// probes it, remembers it as a manual address (re-probed every ProbeInterval) and
// returns the peer. The address is remembered even if the probe fails (the error is
// still returned) so it can come online later. An address that turns out to be
// this device is not remembered.
func (s *Service) AddManual(ctx context.Context, addr string) (Peer, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	norm, err := normalizeAddr(ctx, addr, s.opts.Port, true)
	if err != nil {
		return Peer{}, err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return Peer{}, errClosed
	}
	err = s.addManualLocked(norm)
	s.mu.Unlock()
	if err != nil {
		return Peer{}, err
	}
	if s.opts.Probe == nil {
		return Peer{}, fmt.Errorf("cannot check %s: probing is not configured", norm)
	}
	info, perr := s.probe(ctx, norm, probeTimeout)
	p, err := s.applyProbe(norm, info, perr, false)
	switch {
	case err == nil:
		return p, nil
	case errors.Is(err, errSelfAddr):
		s.mu.Lock()
		s.removeManualLocked(norm)
		s.mu.Unlock()
		return Peer{}, fmt.Errorf("%s is this device", norm)
	case errors.Is(err, errTableFull):
		return Peer{}, fmt.Errorf("found a ChimeraLink device at %s, but %w; it's added as soon as there is room", norm, err)
	default:
		return Peer{}, fmt.Errorf("no ChimeraLink device answered at %s: %w", norm, err)
	}
}

// RemoveManual forgets a manual address (normalised the same way as AddManual).
// A device that was online only through that address disappears immediately.
func (s *Service) RemoveManual(addr string) {
	key := s.manualKey(addr)
	if key == "" {
		return
	}
	s.mu.Lock()
	s.removeManualLocked(key)
	s.mu.Unlock()
}

// SetManual replaces the set of manual addresses (from config at startup) and probes
// them in the background. Invalid entries are logged and skipped; hostnames are
// resolved in the background (after Start).
func (s *Service) SetManual(addrs []string) {
	var lits, hosts []string
	for _, a := range addrs {
		n, err := normalizeAddr(s.ctx, a, s.opts.Port, false)
		switch {
		case err == nil:
			if !slices.Contains(lits, n) {
				lits = append(lits, n)
			}
		case errors.Is(err, errNeedsResolve):
			hosts = append(hosts, a)
		default:
			s.logf("discovery: ignoring manual address %q: %v", a, err)
		}
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.manualGen++
	gen := s.manualGen
	for _, a := range slices.Clone(s.manual) {
		if !slices.Contains(lits, a) {
			s.removeManualLocked(a)
		}
	}
	var dropped []string
	for _, a := range lits {
		if err := s.addManualLocked(a); err != nil {
			dropped = append(dropped, a)
		}
	}
	started := s.started && s.conn != nil
	if !started {
		s.pendingHosts = hosts // resolved by Start
	} else if len(hosts) > 0 {
		s.wg.Go(func() { s.resolveManual(gen, hosts) })
	}
	s.mu.Unlock()
	if len(dropped) > 0 {
		s.logf("discovery: ignoring %d manual addresses beyond the limit of %d: %v", len(dropped), maxManual, dropped)
	}
	if started {
		signal(s.probeCh)
	}
}

// ManualAddrs returns the normalised manual addresses.
func (s *Service) ManualAddrs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.manual)
}

// Learn records an authenticated contact: device info (already verified by TLS) seen
// from remoteIP. The peer is added/refreshed with address remoteIP:info.Port and
// source "learned" (unless it is already known by broadcast, in which case only the
// address list/LastSeen are refreshed). The address is re-probed every ProbeInterval.
// Like every TLS introduction it is exempt from the per-address limit on new
// devices; it needs room in the table only.
func (s *Service) Learn(info protocol.DeviceInfo, remoteIP string) {
	clean, err := sanitizeDevice(info)
	if err != nil {
		s.logEvery("learn invalid", time.Minute, "discovery: ignoring contact with invalid device info: %v", err)
		return
	}
	ip, ok := parseRemoteIP(remoteIP)
	if !ok || clean.ID == s.selfID() {
		return
	}
	addr := addrString(ip, clean.Port)
	now := time.Now()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	t := s.targets[addr]
	if t == nil && len(s.targets)-len(s.manual) < maxAuto {
		t = &target{addr: addr, source: SourceLearned}
		s.targets[addr] = t
	}
	source := SourceLearned
	if t != nil {
		t.id, t.lastOK, t.lastErr = clean.ID, now, ""
		if t.source == SourceManual {
			source = SourceManual
		}
	}
	_, adm := s.observeTCPLocked(clean, addr, source, now)
	s.mu.Unlock()
	s.logAdmission(adm, netip.Addr{})
}

// manualKey maps a user-supplied address to the stored manual address.
func (s *Service) manualKey(addr string) string {
	a := strings.TrimSpace(addr)
	s.mu.Lock()
	found := slices.Contains(s.manual, a)
	s.mu.Unlock()
	if found {
		return a
	}
	n, err := normalizeAddr(s.ctx, a, s.opts.Port, true)
	if err != nil {
		return ""
	}
	return n
}

// addManualLocked adds (or upgrades to manual) a probe target.
func (s *Service) addManualLocked(addr string) error {
	if t := s.targets[addr]; t != nil {
		if t.source != SourceManual {
			t.source = SourceManual
			s.manual = append(s.manual, addr)
		}
		return nil
	}
	if len(s.manual) >= maxManual {
		return fmt.Errorf("too many manual addresses (limit %d)", maxManual)
	}
	s.targets[addr] = &target{addr: addr, source: SourceManual}
	s.manual = append(s.manual, addr)
	return nil
}

// removeManualLocked forgets a manual address. If no other probe target vouches
// for the device found there, its probe freshness ends now, and the address is
// dropped from its list unless UDP still confirms it.
func (s *Service) removeManualLocked(addr string) {
	t := s.targets[addr]
	if t == nil || t.source != SourceManual {
		return
	}
	delete(s.targets, addr)
	s.manual = slices.DeleteFunc(s.manual, func(a string) bool { return a == addr })
	p := s.peers[t.id]
	if t.id == "" || p == nil {
		return
	}
	now := time.Now()
	vouched := false
	for _, o := range s.targets {
		if o.id == t.id && now.Sub(o.lastOK) <= s.offlineAfter() {
			vouched = true
			break
		}
	}
	if !vouched {
		p.tcpSeen, p.tcpSource = time.Time{}, ""
	}
	p.addrs = slices.DeleteFunc(p.addrs, func(a addrEntry) bool {
		return a.addr == addr && (a.udpSeen.IsZero() || now.Sub(a.udpSeen) > s.opts.Expiry)
	})
	if !s.onlineLocked(p, now) || len(p.addrs) == 0 {
		s.removePeerLocked(t.id, 0, now)
		return
	}
	s.markDirtyLocked()
}

// resolveManual resolves SetManual hostnames and adds them, unless a newer
// SetManual call replaced the set meanwhile.
func (s *Service) resolveManual(gen uint64, hosts []string) {
	added := false
	for _, h := range hosts {
		n, err := normalizeAddr(s.ctx, h, s.opts.Port, true)
		if err != nil {
			if s.ctx.Err() != nil {
				return
			}
			s.logf("discovery: ignoring manual address %q: %v", h, err)
			continue
		}
		s.mu.Lock()
		if s.closed || s.manualGen != gen {
			s.mu.Unlock()
			return
		}
		err = s.addManualLocked(n)
		s.mu.Unlock()
		if err != nil {
			s.logf("discovery: ignoring manual address %q: %v", h, err)
			continue
		}
		added = true
	}
	if added {
		signal(s.probeCh)
	}
}

// probeLoop re-probes every target each ProbeInterval (and on demand).
func (s *Service) probeLoop() {
	if s.opts.Probe == nil {
		return
	}
	t := time.NewTicker(s.opts.ProbeInterval)
	defer t.Stop()
	for {
		s.probeRound()
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		case <-s.probeCh:
		}
	}
}

// probeRound probes all idle targets, probeConcurrency at a time, and waits for
// them so rounds never overlap.
func (s *Service) probeRound() {
	s.mu.Lock()
	addrs := make([]string, 0, len(s.targets))
	for addr, t := range s.targets {
		if !t.busy {
			t.busy = true
			addrs = append(addrs, addr)
		}
	}
	s.mu.Unlock()

	sem := make(chan struct{}, probeConcurrency)
	var wg sync.WaitGroup
	for i, addr := range addrs {
		select {
		case sem <- struct{}{}:
		case <-s.ctx.Done():
			s.releaseTargets(addrs[i:])
			wg.Wait()
			return
		}
		wg.Go(func() {
			defer func() { <-sem }()
			info, err := s.probe(s.ctx, addr, probeTimeout)
			_, _ = s.applyProbe(addr, info, err, true)
		})
	}
	wg.Wait()
}

// releaseTargets clears the busy flag of targets that were not probed.
func (s *Service) releaseTargets(addrs []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range addrs {
		if t := s.targets[a]; t != nil {
			t.busy = false
		}
	}
}

// probe asks Options.Probe for the device info at addr and validates it.
func (s *Service) probe(ctx context.Context, addr string, timeout time.Duration) (protocol.DeviceInfo, error) {
	if s.opts.Probe == nil {
		return protocol.DeviceInfo{}, errors.New("probing is not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	info, err := s.opts.Probe(ctx, addr)
	if err != nil {
		return protocol.DeviceInfo{}, err
	}
	return sanitizeDevice(info)
}

// applyProbe stores the outcome of probing the target at addr and, on success,
// confirms the device there. Results for targets forgotten meanwhile are dropped.
// A device found this way is exempt from the per-address limit on new devices
// (it answered over TLS); it needs room in the table only.
func (s *Service) applyProbe(addr string, info protocol.DeviceInfo, perr error, fromLoop bool) (Peer, error) {
	self := ""
	if perr == nil {
		self = s.selfID()
	}
	now := time.Now()
	var adm admission
	s.mu.Lock()
	defer func() {
		s.mu.Unlock()
		s.logAdmission(adm, netip.Addr{})
	}()
	t := s.targets[addr]
	if t != nil && fromLoop {
		t.busy = false
	}
	switch {
	case s.closed:
		return Peer{}, errClosed
	case t == nil:
		if perr != nil {
			return Peer{}, perr
		}
		return Peer{}, errForgotten
	case perr != nil:
		t.lastErr = perr.Error()
		return Peer{}, perr
	case info.ID == self:
		t.lastErr = errSelfAddr.Error()
		if t.source != SourceManual {
			delete(s.targets, addr)
		}
		return Peer{}, errSelfAddr
	}
	t.id, t.lastOK, t.lastErr = info.ID, now, ""
	var p *peerEntry
	p, adm = s.observeTCPLocked(info, addr, t.source, now)
	if p == nil {
		return Peer{}, errTableFull
	}
	return s.exportLocked(p, now), nil
}
