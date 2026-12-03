// Package discovery finds other ChimeraLink devices on the local network using UDP
// announcements (multicast + broadcast), with subnet-scan, manual-address and
// learned-address fallbacks, and maintains the table of online peers.
//
// How it works (docs/SPEC.md §2.2):
//
//   - Every instance binds UDP 0.0.0.0:Options.Port with SO_REUSEADDR (plus
//     SO_REUSEPORT on unix) so several instances can share the port, joins the
//     multicast group protocol.MulticastGroup on every suitable interface and
//     announces its protocol.DeviceInfo every Interval (±20 % jitter) to the group
//     (once per interface), to each interface's directed broadcast address, to
//     255.255.255.255 and to Options.ExtraTargets. Multicast and broadcast copies
//     are sent only where they leave from one of the device's own addresses that
//     its datagrams list (see below): the group out of an interface whose first
//     address is listed, a directed broadcast when the interface's first address
//     in that subnet is listed, 255.255.255.255 while the default-route address is
//     listed.
//   - Every datagram (announce, reply, bye) is signed with the device's identity
//     key (Options.Signer) and carries a timestamp that grows with every datagram
//     and the sender's own IPv4 addresses (at most 32: the address the kernel
//     uses for the IPv4 default route first, then those of interfaces with
//     physical-looking names, the others, and bridges and virtual interfaces
//     last); a reply also names the device it answers (protocol.Announcement).
//     Receivers drop datagrams that are malformed, unsigned or not signed by the
//     key of the device ID they carry, that come from a source IP the sender did
//     not sign as its own, replies meant for another device, and datagrams not
//     newer than the newest one accepted from that device. So a LAN host can
//     neither change another device's name, receive mode, port or addresses nor
//     remove it.
//   - Receivers record the sender at packet source IP + device port, and answer
//     query announcements, as well as announcements from devices they have not
//     heard from for 15 s, with a unicast reply addressed to that device (at most
//     one per second per device).
//   - A "bye" removes the sender at once; UDP peers otherwise expire after
//     Expiry. Either way the newest timestamp of a device that left the table is
//     remembered for an hour, so replays of its older datagrams are ignored.
//   - The table holds at most 512 devices. UDP datagrams from one source IP may
//     add at most 16 devices per minute that the table doesn't remember (not in
//     the table, no timestamp remembered within the hour); devices Options.Keep
//     reports and devices introduced over TLS (probes, scans, Learn) are exempt,
//     since a LAN host can spoof any source IP but not a TLS connection. When the
//     table is full, the least recently seen device that is neither kept nor
//     confirmed over TLS within Expiry makes room for a newcomer.
//   - Devices that UDP cannot reach are probed over HTTPS (Options.Probe): manual
//     addresses, addresses learned from authenticated offers (Learn) and hosts
//     found by the subnet scan. They are re-probed every ProbeInterval and go
//     offline after 2.5 × ProbeInterval without a successful probe.
//   - A peer stays online while any of its sources (UDP or probing) is fresh.
package discovery

import (
	"context"
	"crypto"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/ipv4"

	"chimeralink/internal/protocol"
)

// Peer sources.
const (
	SourceBroadcast = "broadcast" // learned from a UDP announce/reply
	SourceScan      = "scan"      // found by subnet scan
	SourceManual    = "manual"    // user-added address
	SourceLearned   = "learned"   // contacted us with an authenticated offer
)

// Peer is an online device.
type Peer struct {
	Info     protocol.DeviceInfo `json:"info"`
	Addrs    []string            `json:"addrs"`  // "ip:port", most recently confirmed first, deduped
	Source   string              `json:"source"` // Source* constant of the most recent confirmation
	LastSeen time.Time           `json:"last_seen"`
}

// Options configures a Service.
type Options struct {
	// Port is the UDP discovery port (also the default peer TCP port for scans and
	// manual addresses without a port). Default protocol.DefaultPort.
	Port int
	// Self returns this device's current info (its Port is the peer TCP port).
	Self func() protocol.DeviceInfo
	// Signer is this device's identity key (an ECDSA P-256 key): the lowercase hex
	// SHA-256 of its public key's SPKI DER (x509.MarshalPKIXPublicKey) is
	// Self().ID. Every datagram (announce, reply, bye) is signed with it so other
	// devices can verify it (docs/SPEC.md §2.2, protocol.Announcement). Required:
	// Start fails without it or when it does not match Self().ID.
	Signer crypto.Signer
	// Keep, if set, reports devices that must never be evicted when the peer table
	// is full and that are exempt from the limit on new devices per source IP (the
	// app passes "is this device trusted"). It is called with the table lock held,
	// so it must be cheap, must not call back into the Service and must not wait
	// for anything that may call into the Service.
	//
	// The limit on new devices per source IP (16 per minute) applies only to
	// devices that UDP datagrams introduce and that the table doesn't remember
	// (neither in the table nor left it within the last hour); devices that answer
	// over TLS (manual addresses, Learn, scans) are never limited by it.
	Keep func(id string) bool
	// Probe fetches and authenticates a device's info over HTTPS (peer.Client.Info with
	// expectedID ""). Used by scans, manual and learned peers.
	Probe func(ctx context.Context, addr string) (protocol.DeviceInfo, error)
	// OnChange is called (debounced, at most every 200 ms, from a service goroutine)
	// when the online peer set or any peer's info/addresses change.
	OnChange func()
	// Interval between periodic announcements (default 5 s, ±1 s jitter).
	Interval time.Duration
	// Expiry for UDP-learned peers (default 20 s).
	Expiry time.Duration
	// ProbeInterval for manual/learned/scan peers (default 30 s; they go offline after
	// 2.5 × ProbeInterval without a successful probe).
	ProbeInterval time.Duration
	// Logf may be nil.
	Logf func(format string, args ...any)

	// ExtraTargets are additional unicast UDP "ip:port" destinations for every
	// announcement (used for tests and for multiple instances on one host).
	ExtraTargets []string
	// Loopback also announces on / accepts from loopback interfaces (tests).
	Loopback bool
	// NoMulticast / NoBroadcast disable the respective announcement paths.
	NoMulticast bool
	NoBroadcast bool
	// NoAutoScan disables the automatic subnet scan (manual Scan/Refresh still work).
	NoAutoScan bool
}

// Stats are diagnostic counters.
type Stats struct {
	Sent        uint64    `json:"sent"`     // datagrams sent
	Received    uint64    `json:"received"` // valid (correctly signed) datagrams received (not our own)
	Invalid     uint64    `json:"invalid"`  // malformed, unsigned, forged or relayed datagrams, replies meant for others
	SendErrors  uint64    `json:"send_errors"`
	LastError   string    `json:"last_error,omitempty"`
	UDPPort     int       `json:"udp_port"`   // actually bound UDP port (0 if not bound)
	Multicast   bool      `json:"multicast"`  // joined the group on ≥ 1 interface
	Interfaces  []string  `json:"interfaces"` // interface names used for announcements
	LastScan    time.Time `json:"last_scan"`
	ScanFound   int       `json:"scan_found"`
	ScanRunning bool      `json:"scan_running"`
}

// InterfaceAddr is a local IPv4 address.
type InterfaceAddr struct {
	Name      string `json:"name"`
	IP        string `json:"ip"`
	Prefix    int    `json:"prefix"`
	Broadcast string `json:"broadcast"`
}

// Timing and size limits that are not configurable through Options.
const (
	defaultInterval      = 5 * time.Second
	defaultExpiry        = 20 * time.Second
	defaultProbeInterval = 30 * time.Second
	minDuration          = 10 * time.Millisecond // floor for configured durations

	replyUnseenAfter = 15 * time.Second // reply to announcements of peers silent for this long
	replyMinGap      = time.Second      // at most one reply per peer ID per second
	replyRate        = 50               // global reply budget per second (spoofing guard)

	rescanEvery  = 30 * time.Second // interface re-check period
	rescanMinGap = 5 * time.Second  // earliest re-check after a send failure

	probeTimeout     = 3 * time.Second
	probeConcurrency = 8

	scanProbeTimeout = 800 * time.Millisecond
	scanWorkers      = 128
	autoScanDelay    = 3 * time.Second
	autoScanEvery    = 2 * time.Minute
	autoScanCheck    = 5 * time.Second

	notifyMinGap   = 200 * time.Millisecond
	sendTimeout    = time.Second
	byeTimeout     = 250 * time.Millisecond
	closeWait      = 2 * time.Second
	resolveTimeout = 3 * time.Second
	stickyWindow   = time.Second // see peerEntry.confirm

	dupWindow   = stickyWindow // copies of a datagram (equal ts) count only this long
	tsMemoryFor = time.Hour    // how long the newest ts of a device that left the table is kept
	newIDWindow = time.Minute  // window of the per-source limit on new devices

	maxAddrs        = 4    // addresses kept per peer
	maxOwnAddrs     = 32   // addresses in the "addrs" field of a datagram
	maxPeers        = 512  // peer table size (spoofing guard)
	maxManual       = 256  // manual addresses
	maxAuto         = 512  // learned + scan probe targets
	maxByeUnicast   = 64   // unicast byes to peers on non-standard UDP ports
	maxRemembered   = 4096 // devices whose newest ts is remembered after they left the table
	newIDsPerSource = 16   // devices the table doesn't remember that UDP datagrams from one source IP may add per newIDWindow
	maxSources      = 4096 // source IPs tracked for that limit
	maxKeyCache     = 1024 // parsed public keys kept for signature checks
)

var (
	errClosed   = errors.New("discovery: service is closed")
	errNoSocket = errors.New("discovery: not started")
)

// Service is the discovery engine. Safe for concurrent use.
//
// Lock order: s.mu and s.sendMu are never held at the same time; s.logMu is a
// leaf lock. Callbacks (Self, Probe, OnChange, Logf) are never called with s.mu
// or s.sendMu held.
type Service struct {
	opts       Options          // with defaults applied
	extra      []netip.AddrPort // parsed ExtraTargets
	loopbackOK bool             // accept datagrams from loopback source addresses
	// listIfaces enumerates the suitable interfaces (replaced in tests).
	listIfaces func() []ifaceAddrs
	// defaultRoute returns the address the kernel uses for the IPv4 default
	// route, ranked first among our own addresses (defaultRouteAddr; replaced in
	// tests).
	defaultRoute func() netip.Addr
	// Auto-scan timing (constants, shortened in tests).
	autoScanDelay, autoScanEvery, autoScanCheck time.Duration

	ctx       context.Context // service lifetime; cancelled by Close
	cancel    context.CancelFunc
	wg        sync.WaitGroup // every service goroutine
	closeOnce sync.Once

	// Wake-ups for the loops (capacity 1, never block the sender).
	announceCh   chan struct{}
	probeCh      chan struct{}
	dirtyCh      chan struct{}
	pendingQuery atomic.Bool // next triggered announcement is a query
	forceRescan  atomic.Bool // re-check interfaces before the next announcement
	needRescan   atomic.Bool // a send failed: re-check interfaces soon

	// Socket, set once by Start (under mu) before any goroutine uses it.
	conn         *net.UDPConn
	pc           *ipv4.PacketConn
	fallbackPort bool // bound an ephemeral port instead of opts.Port

	sendMu     sync.Mutex // serialises SetMulticastInterface + WriteTo pairs
	sendClosed bool       // guarded by sendMu; no datagram leaves after the bye

	selfIDCache atomic.Pointer[string]
	lastSelf    atomic.Pointer[protocol.DeviceInfo] // last announced info, used for the bye
	signKey     signingKey                          // Options.Signer's public key (set by New)
	keys        keyCache                            // parsed public keys of other devices

	sent, received, invalid, sendErrors atomic.Uint64
	ownDropped                          atomic.Uint64 // our own datagrams (multicast loop)
	ignored                             atomic.Uint64 // valid-looking datagrams that could not change anything

	// Owned by the announce goroutine (and by Start before it runs).
	joined        map[int]joinedIface
	lastRescan    time.Time
	listSig       string    // listSignature of the interfaces at the last re-check
	noInterfaces  bool      // the last re-check found nothing to announce on
	lastSignature []peerSig // owned by the notify goroutine

	logMu  sync.Mutex
	logged map[string]time.Time // rate-limited log keys

	mu              sync.Mutex
	started, closed bool
	stopWatch       func() bool // stops the Start-context watcher
	udpPort         int
	peers           map[string]*peerEntry
	gone            tsMemory           // newest ts of devices that left the table
	newIDs          sourceLimiter      // new devices per source IP
	selfAddrs       []string           // our "addrs" (ownAddrs), set by rescanWith
	targets         map[string]*target // probe targets by "ip:port"
	manual          []string           // manual target addresses in insertion order
	manualGen       uint64             // bumped by SetManual
	pendingHosts    []string           // SetManual hostnames waiting for Start
	replies         map[string]time.Time
	replyBudget     tokenBucket
	mcIfaces        []net.Interface
	bcAddrs         []netip.AddrPort
	ifNames         []string
	multicastJoined bool
	lastErr         string
	scan            *scanRun
	scanStarted     time.Time
	lastScan        time.Time
	scanFound       int
}

// New creates a service (no network activity until Start). A missing or
// unsuitable Options.Signer is reported by Start.
func New(opts Options) *Service {
	o := opts
	if o.Port < 1 || o.Port > 65535 {
		o.Port = protocol.DefaultPort
	}
	o.Interval = durationOr(o.Interval, defaultInterval)
	o.Expiry = durationOr(o.Expiry, defaultExpiry)
	o.ProbeInterval = durationOr(o.ProbeInterval, defaultProbeInterval)
	o.ExtraTargets = slices.Clone(o.ExtraTargets)

	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		opts:        o,
		loopbackOK:  o.Loopback,
		signKey:     newSigningKey(o.Signer),
		ctx:         ctx,
		cancel:      cancel,
		announceCh:  make(chan struct{}, 1),
		probeCh:     make(chan struct{}, 1),
		dirtyCh:     make(chan struct{}, 1),
		joined:      make(map[int]joinedIface),
		logged:      make(map[string]time.Time),
		peers:       make(map[string]*peerEntry),
		targets:     make(map[string]*target),
		replies:     make(map[string]time.Time),
		replyBudget: tokenBucket{rate: replyRate, burst: replyRate},

		autoScanDelay: autoScanDelay,
		autoScanEvery: autoScanEvery,
		autoScanCheck: autoScanCheck,
	}
	s.listIfaces = func() []ifaceAddrs { return listInterfaces(o.Loopback) }
	s.defaultRoute = defaultRouteAddr
	for _, t := range o.ExtraTargets {
		ap, err := parseTargetAddr(t, o.Port)
		if err != nil {
			s.logf("discovery: ignoring extra target %q: %v", t, err)
			continue
		}
		// Instances on the same host talk over loopback; accept their datagrams.
		if ap.Addr().IsLoopback() {
			s.loopbackOK = true
		}
		if !slices.Contains(s.extra, ap) {
			s.extra = append(s.extra, ap)
		}
	}
	return s
}

// Start binds UDP 0.0.0.0:Port with SO_REUSEADDR (+SO_REUSEPORT on unix) so several
// instances can share it; if binding the port fails it binds an ephemeral port (it can
// still discover peers through their replies). Joins the multicast group on every
// suitable interface (re-checked every 30 s and on failures), starts the announce,
// receive, expiry, probe and auto-scan loops, and sends a query announcement.
// Returns an error if Options.Self is missing, if Options.Signer is missing, not
// an ECDSA P-256 key or not the key of Self().ID, or if no UDP socket at all could
// be opened.
//
// ctx bounds the service lifetime: when it is cancelled the service shuts down as
// if Close had been called.
func (s *Service) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.opts.Self == nil {
		return errors.New("discovery: Options.Self is required")
	}
	if s.signKey.err != nil {
		return s.signKey.err
	}
	if id := s.opts.Self().ID; id != s.signKey.id {
		return fmt.Errorf("discovery: Options.Signer is not this device's identity key (it belongs to device %s, this device is %s)",
			shortID(s.signKey.id), shortID(id))
	}
	s.mu.Lock()
	switch {
	case s.closed:
		s.mu.Unlock()
		return errClosed
	case s.started:
		s.mu.Unlock()
		return errors.New("discovery: already started")
	}
	s.started = true
	s.mu.Unlock()

	conn, fallback, err := listenUDP(s.opts.Port)
	if err != nil {
		s.mu.Lock()
		s.started = false
		s.mu.Unlock()
		return fmt.Errorf("discovery: cannot open a UDP socket: %w", err)
	}
	port := udpPortOf(conn)
	if fallback {
		s.logf("discovery: UDP port %d is unavailable, using port %d (peers are found through their replies)", s.opts.Port, port)
	}
	pc := ipv4.NewPacketConn(conn)
	if !s.opts.NoMulticast {
		if err := pc.SetMulticastTTL(1); err != nil {
			s.logf("discovery: cannot set multicast TTL: %v", err)
		}
		if err := pc.SetMulticastLoopback(true); err != nil {
			s.logf("discovery: cannot enable multicast loopback: %v", err)
		}
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = conn.Close()
		return errClosed
	}
	s.conn, s.pc, s.fallbackPort, s.udpPort = conn, pc, fallback, port
	s.mu.Unlock()

	// The announce goroutine owns the interface state from here on.
	s.rescan(time.Now())

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errClosed
	}
	hosts, gen := s.pendingHosts, s.manualGen
	s.pendingHosts = nil
	s.wg.Go(s.receiveLoop)
	s.wg.Go(s.announceLoop)
	s.wg.Go(s.expiryLoop)
	s.wg.Go(s.notifyLoop)
	s.wg.Go(s.probeLoop)
	if !s.opts.NoAutoScan {
		s.wg.Go(s.autoScanLoop)
	}
	if len(hosts) > 0 {
		s.wg.Go(func() { s.resolveManual(gen, hosts) })
	}
	s.stopWatch = context.AfterFunc(ctx, func() { _ = s.Close() })
	return nil
}

// Close sends a "bye" announcement (best effort), stops all goroutines and closes
// sockets. Idempotent. It must not be called from the OnChange or Probe callbacks
// (it waits up to 2 s for the goroutine running them).
func (s *Service) Close() error {
	s.closeOnce.Do(func() { s.shutdown(true) })
	return nil
}

// closeWithoutBye shuts the service down like Close but suppresses the bye, as if
// the process had been killed (tests).
func (s *Service) closeWithoutBye() {
	s.closeOnce.Do(func() { s.shutdown(false) })
}

// shutdown stops the loops first (so no announcement can follow the bye), sends
// the bye, closes the socket and waits for every goroutine (bounded).
func (s *Service) shutdown(bye bool) {
	s.mu.Lock()
	s.closed = true
	stop, conn := s.stopWatch, s.conn
	s.mu.Unlock()
	if stop != nil {
		stop()
	}
	s.cancel()
	if conn != nil {
		var payload []byte
		var dests []dest
		if bye {
			payload, dests = s.byePlan()
		}
		s.sendMu.Lock()
		if len(payload) > 0 {
			deadline := time.Now().Add(byeTimeout)
			_ = conn.SetWriteDeadline(deadline)
			for _, d := range dests {
				if time.Now().After(deadline) {
					break
				}
				_ = s.writeLocked(payload, d)
			}
		}
		s.sendClosed = true
		s.sendMu.Unlock()
		_ = conn.Close()
	}
	s.waitGoroutines()
	s.mu.Lock()
	s.udpPort = 0
	clear(s.peers)
	s.gone.reset()
	s.newIDs.reset()
	s.mu.Unlock()
}

// waitGoroutines waits (at most closeWait) for every service goroutine.
func (s *Service) waitGoroutines() {
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	t := time.NewTimer(closeWait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		s.logf("discovery: background tasks did not stop within %v", closeWait)
	}
}

// AnnounceNow sends an announcement immediately (e.g. after a name change).
// It returns at once; the announce goroutine does the sending.
func (s *Service) AnnounceNow() {
	if s.running() {
		signal(s.announceCh)
	}
}

// Refresh sends a query announcement and starts a subnet scan in the background.
// It also re-checks the network interfaces and re-probes manual/learned peers.
func (s *Service) Refresh() {
	if !s.running() {
		return
	}
	s.forceRescan.Store(true)
	s.pendingQuery.Store(true)
	signal(s.announceCh)
	signal(s.probeCh)
	s.goTracked(func() { s.Scan(s.ctx) })
}

// Stats returns diagnostic counters.
func (s *Service) Stats() Stats {
	s.mu.Lock()
	st := Stats{
		LastError:   s.lastErr,
		UDPPort:     s.udpPort,
		Multicast:   s.multicastJoined,
		Interfaces:  slices.Clone(s.ifNames),
		LastScan:    s.lastScan,
		ScanFound:   s.scanFound,
		ScanRunning: s.scan != nil,
	}
	s.mu.Unlock()
	st.Sent = s.sent.Load()
	st.Received = s.received.Load()
	st.Invalid = s.invalid.Load()
	st.SendErrors = s.sendErrors.Load()
	if st.Interfaces == nil {
		st.Interfaces = []string{}
	}
	return st
}

// running reports whether Start succeeded and Close has not been called.
func (s *Service) running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started && !s.closed && s.conn != nil
}

// goTracked runs f in a goroutine that Close waits for. It returns false (and does
// not run f) once the service is closed.
func (s *Service) goTracked(f func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.wg.Go(f)
	return true
}

// selfID returns this device's ID (cached: it never changes while running).
func (s *Service) selfID() string {
	if p := s.selfIDCache.Load(); p != nil {
		return *p
	}
	if s.opts.Self == nil {
		return ""
	}
	id := s.opts.Self().ID
	if protocol.ValidDeviceID(id) {
		s.selfIDCache.Store(&id)
	}
	return id
}

// shortID formats the start of a device ID for messages ("4F2A-9C1B", like
// identity.ShortID), or quotes it when it is not a device ID.
func shortID(id string) string {
	if !protocol.ValidDeviceID(id) {
		return strconv.Quote(id)
	}
	return strings.ToUpper(id[:4] + "-" + id[4:8])
}

// offlineAfter is how long a probed peer stays online without a successful probe.
func (s *Service) offlineAfter() time.Duration {
	return s.opts.ProbeInterval * 5 / 2
}

// listenUDP binds 0.0.0.0:port with address reuse, falling back to an ephemeral
// port. fallback reports whether the fallback was used.
func listenUDP(port int) (conn *net.UDPConn, fallback bool, err error) {
	lc := net.ListenConfig{Control: reuseControl}
	pconn, err := lc.ListenPacket(context.Background(), "udp4", ":"+strconv.Itoa(port))
	if err == nil {
		return asUDP(pconn, false)
	}
	pconn, err2 := net.ListenPacket("udp4", ":0")
	if err2 != nil {
		return nil, false, errors.Join(err, err2)
	}
	return asUDP(pconn, true)
}

func asUDP(pconn net.PacketConn, fallback bool) (*net.UDPConn, bool, error) {
	uc, ok := pconn.(*net.UDPConn)
	if !ok {
		_ = pconn.Close()
		return nil, false, fmt.Errorf("unexpected packet connection type %T", pconn)
	}
	return uc, fallback, nil
}

func udpPortOf(c *net.UDPConn) int {
	if a, ok := c.LocalAddr().(*net.UDPAddr); ok {
		return a.Port
	}
	return 0
}

// durationOr returns def for non-positive d, else d (at least minDuration).
func durationOr(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return max(d, minDuration)
}

// signal wakes a loop without blocking (the channel has capacity 1).
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// sleepCtx sleeps for d and reports false if ctx ended first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// logf logs through Options.Logf when set.
func (s *Service) logf(format string, args ...any) {
	if s.opts.Logf != nil {
		s.opts.Logf(format, args...)
	}
}

// logEvery logs at most once per interval for a given key (e.g. per destination).
func (s *Service) logEvery(key string, every time.Duration, format string, args ...any) {
	if s.opts.Logf == nil {
		return
	}
	now := time.Now()
	s.logMu.Lock()
	if last, ok := s.logged[key]; ok && now.Sub(last) < every {
		s.logMu.Unlock()
		return
	}
	if len(s.logged) >= 1024 {
		clear(s.logged)
	}
	s.logged[key] = now
	s.logMu.Unlock()
	s.opts.Logf(format, args...)
}

// tokenBucket is a small rate limiter (not safe for concurrent use; guarded by mu).
type tokenBucket struct {
	rate, burst float64
	tokens      float64
	last        time.Time
}

// take consumes one token if available.
func (b *tokenBucket) take(now time.Time) bool {
	if b.last.IsZero() {
		b.tokens = b.burst
	} else if dt := now.Sub(b.last).Seconds(); dt > 0 {
		b.tokens = min(b.burst, b.tokens+dt*b.rate)
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
