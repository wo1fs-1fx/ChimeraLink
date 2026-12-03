package discovery

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"chimeralink/internal/protocol"
)

// testID returns a valid (64 lowercase hex) device ID derived from n. Use it only
// for devices that never send datagrams (probed devices, table internals); every
// datagram sender needs a testKey.
func testID(n int) string { return fmt.Sprintf("%064x", n) }

// devInfo returns a complete DeviceInfo.
func devInfo(id, name string, port int) protocol.DeviceInfo {
	return protocol.DeviceInfo{
		ID:       id,
		Name:     name,
		Platform: protocol.PlatformLinux,
		Kind:     "desktop",
		Version:  "1.0.0-test",
		Protocol: protocol.Version,
		Port:     port,
		Receive:  protocol.ReceiveEveryone,
	}
}

// testKey is a device identity: an ECDSA P-256 key and the device ID derived
// from it (lowercase hex SHA-256 of its SubjectPublicKeyInfo DER), like
// identity.LoadOrCreate makes.
type testKey struct {
	priv *ecdsa.PrivateKey
	der  []byte // SubjectPublicKeyInfo
	id   string
}

func newTestKey(t testing.TB) testKey {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	der, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	sum := sha256.Sum256(der)
	return testKey{priv: priv, der: der, id: hex.EncodeToString(sum[:])}
}

// keyB64 is the "key" field of k's datagrams.
func (k testKey) keyB64() string { return base64.StdEncoding.EncodeToString(k.der) }

// sign returns the "sig" field for a datagram with these fields and exactly these
// device bytes.
func (k testKey) sign(t testing.TB, typ protocol.AnnounceType, query bool, ts int64, to string, addrs []string, devJSON []byte) string {
	t.Helper()
	digest := sha256.Sum256(signedBytes(typ, query, ts, to, addrs, devJSON))
	sig, err := ecdsa.SignASN1(rand.Reader, k.priv, digest[:])
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return base64.StdEncoding.EncodeToString(sig)
}

// wire returns a correctly signed datagram, as a struct that tests may tamper with.
func (k testKey) wire(t testing.TB, typ protocol.AnnounceType, query bool, ts int64, to string, addrs []string, devJSON []byte) wireAnnouncement {
	t.Helper()
	return wireAnnouncement{
		Magic: protocol.AnnounceMagic, Proto: protocol.Version, Type: typ, Query: query,
		TS: ts, To: to, Addrs: addrs, Key: k.keyB64(), Sig: k.sign(t, typ, query, ts, to, addrs, devJSON), Device: devJSON,
	}
}

// resign signs w again after a test changed its fields (with k's key).
func (k testKey) resign(t testing.TB, w *wireAnnouncement) {
	t.Helper()
	w.Sig = k.sign(t, w.Type, w.Query, w.TS, w.To, w.Addrs, w.Device)
}

// testPeer is a fake device that signs its datagrams like a real one.
type testPeer struct {
	testKey
	info  protocol.DeviceInfo
	addrs []string     // its own IPv4 addresses: the "addrs" of its datagrams
	ts    atomic.Int64 // last timestamp used
}

// newTestPeer returns a device whose datagrams list addrs as its own addresses
// (127.0.0.1 if none are given): receivers accept them only from those source IPs.
func newTestPeer(t testing.TB, name string, port int, addrs ...string) *testPeer {
	k := newTestKey(t)
	if len(addrs) == 0 {
		addrs = []string{"127.0.0.1"}
	}
	return &testPeer{testKey: k, info: devInfo(k.id, name, port), addrs: addrs}
}

// nextTS returns a timestamp (unix ms) newer than every one p used before.
func (p *testPeer) nextTS() int64 {
	for {
		prev := p.ts.Load()
		ts := max(time.Now().UnixMilli(), prev+1)
		if p.ts.CompareAndSwap(prev, ts) {
			return ts
		}
	}
}

// datagram returns a signed announce or bye carrying p.info with a new timestamp.
func (p *testPeer) datagram(t testing.TB, typ protocol.AnnounceType, query bool) []byte {
	t.Helper()
	return p.datagramWith(t, typ, query, p.nextTS(), p.info)
}

// datagramWith returns a signed announce or bye carrying info with timestamp ts.
func (p *testPeer) datagramWith(t testing.TB, typ protocol.AnnounceType, query bool, ts int64, info protocol.DeviceInfo) []byte {
	t.Helper()
	return encodeWire(t, p.wireOf(t, typ, query, ts, "", info))
}

// reply returns a signed reply to device to, with a new timestamp.
func (p *testPeer) reply(t testing.TB, to string) []byte {
	t.Helper()
	return encodeWire(t, p.wireOf(t, protocol.AnnounceReply, false, p.nextTS(), to, p.info))
}

// wireOf returns a signed datagram of p (its own addresses) as a struct.
func (p *testPeer) wireOf(t testing.TB, typ protocol.AnnounceType, query bool, ts int64, to string, info protocol.DeviceInfo) wireAnnouncement {
	t.Helper()
	return p.wire(t, typ, query, ts, to, p.addrs, mustJSON(t, info))
}

// mustJSON marshals v.
func mustJSON(t testing.TB, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

// encodeWire marshals w as is.
func encodeWire(t testing.TB, w wireAnnouncement) []byte {
	t.Helper()
	return mustJSON(t, w)
}

// reencodeDevice returns datagram b with its device value indented: the same
// JSON value, but not the bytes that were signed. (Marshalling a wireAnnouncement
// cannot do this: encoding/json compacts a RawMessage.)
func reencodeDevice(t testing.TB, b []byte) []byte {
	t.Helper()
	var w wireAnnouncement
	if err := json.Unmarshal(b, &w); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var indented bytes.Buffer
	if err := json.Indent(&indented, w.Device, "", "  "); err != nil {
		t.Fatalf("indent: %v", err)
	}
	out := bytes.Replace(b, w.Device, indented.Bytes(), 1)
	if bytes.Equal(out, b) {
		t.Fatal("device value not found in the datagram")
	}
	return out
}

// v1Datagram is the signed format of builds before discovery v2: no addrs or to,
// signed over "chimeralink-announce-v1\n" + type + "\n" + query + "\n" + ts + "\n" +
// device.
func (p *testPeer) v1Datagram(t testing.TB, typ protocol.AnnounceType, query bool) []byte {
	t.Helper()
	ts := p.nextTS()
	devJSON := mustJSON(t, p.info)
	q := "0"
	if query {
		q = "1"
	}
	digest := sha256.Sum256([]byte("chimeralink-announce-v1\n" + string(typ) + "\n" + q + "\n" + fmt.Sprint(ts) + "\n" + string(devJSON)))
	sig, err := ecdsa.SignASN1(rand.Reader, p.priv, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return mustJSON(t, map[string]any{
		"magic": protocol.AnnounceMagic, "proto": protocol.Version, "type": typ, "query": query, "ts": ts,
		"key": p.keyB64(), "sig": base64.StdEncoding.EncodeToString(sig), "device": json.RawMessage(devJSON),
	})
}

// unsignedDatagram is the pre-signing wire format: no ts, key or sig.
func unsignedDatagram(t testing.TB, typ protocol.AnnounceType, query bool, dev protocol.DeviceInfo) []byte {
	t.Helper()
	return mustJSON(t, map[string]any{
		"magic": protocol.AnnounceMagic, "proto": protocol.Version, "type": typ, "query": query, "device": dev,
	})
}

// selfInfo is a concurrency-safe Options.Self for tests, with the identity key
// that goes into Options.Signer.
type selfInfo struct {
	testKey
	v atomic.Pointer[protocol.DeviceInfo]
}

func newSelf(t testing.TB, name string, port int) *selfInfo {
	s := &selfInfo{testKey: newTestKey(t)}
	d := devInfo(s.id, name, port)
	d.Platform = protocol.PlatformMac
	d.Kind = "laptop"
	s.v.Store(&d)
	return s
}

func (s *selfInfo) get() protocol.DeviceInfo { return *s.v.Load() }

func (s *selfInfo) setName(name string) {
	d := s.get()
	d.Name = name
	s.v.Store(&d)
}

// logSink collects service logs; unlike t.Logf it is safe after the test ended.
type logSink struct {
	mu    sync.Mutex
	lines []string
}

func (l *logSink) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logSink) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// newLogSink returns a sink whose content is printed if the test fails.
func newLogSink(t *testing.T) *logSink {
	l := &logSink{}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("service log:\n%s", l)
		}
	})
	return l
}

// freeUDPPort returns a UDP port that was free a moment ago.
func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenPacket("udp4", ":0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

// waitFor polls cond every 10 ms until it holds or timeout expires.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", timeout, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// setAddrs sets the addresses s announces as its own (as rescanWith would).
func setAddrs(s *Service, addrs ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.selfAddrs = addrs
}

// loopbackOptions returns options for a service that only talks over loopback.
func loopbackOptions(port int, self *selfInfo, logs *logSink, extra ...string) Options {
	return Options{
		Port:         port,
		Self:         self.get,
		Signer:       self.priv,
		Logf:         logs.logf,
		Loopback:     true,
		NoMulticast:  true,
		NoBroadcast:  true,
		NoAutoScan:   true,
		ExtraTargets: extra,
	}
}

// startService creates and starts a service that is closed when the test ends.
func startService(t *testing.T, opts Options) *Service {
	t.Helper()
	s := New(opts)
	if err := s.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if got := s.Stats().UDPPort; got != opts.Port {
		t.Fatalf("bound UDP port %d, want %d", got, opts.Port)
	}
	return s
}

// tableService returns a service that is never started: tests feed datagrams to
// handleDatagram with chosen source addresses and clocks, and nothing runs in the
// background.
func tableService(t *testing.T, self *selfInfo) *Service {
	t.Helper()
	s := New(Options{Self: self.get, Signer: self.priv, Loopback: true, Logf: newLogSink(t).logf})
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// listenLoopback opens a test UDP socket on 127.0.0.1.
func listenLoopback(t *testing.T) *net.UDPConn {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// loopbackDst is 127.0.0.1:port.
func loopbackDst(port int) netip.AddrPort {
	return netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port))
}

// sendRaw sends one datagram.
func sendRaw(t *testing.T, c *net.UDPConn, dst netip.AddrPort, b []byte) {
	t.Helper()
	if _, err := c.WriteToUDPAddrPort(b, dst); err != nil {
		t.Fatalf("send: %v", err)
	}
}

// readAnnouncement reads one datagram from c (or reports false on timeout). It
// fails the test unless the datagram is valid and correctly signed.
func readAnnouncement(t *testing.T, c *net.UDPConn, timeout time.Duration) (protocol.Announcement, netip.AddrPort, bool) {
	t.Helper()
	buf := make([]byte, 8192)
	_ = c.SetReadDeadline(time.Now().Add(timeout))
	n, src, err := c.ReadFromUDPAddrPort(buf)
	if err != nil {
		if ne := net.Error(nil); errors.As(err, &ne) && ne.Timeout() {
			return protocol.Announcement{}, netip.AddrPort{}, false
		}
		t.Fatalf("read: %v", err)
	}
	checkSigned(t, buf[:n])
	var a protocol.Announcement
	if err := json.Unmarshal(buf[:n], &a); err != nil {
		t.Fatalf("service sent invalid JSON %q: %v", buf[:n], err)
	}
	return a, src, true
}

// checkSigned fails the test unless b is a well-formed datagram with a valid
// signature by the key of the device ID it carries.
func checkSigned(t testing.TB, b []byte) datagram {
	t.Helper()
	if len(b) > protocol.MaxAnnounceBytes {
		t.Fatalf("datagram is %d bytes (limit %d)", len(b), protocol.MaxAnnounceBytes)
	}
	d, err := decodeAnnouncement(b)
	if err != nil {
		t.Fatalf("service sent an invalid datagram %q: %v", b, err)
	}
	var kc keyCache
	if !kc.verify(&d) {
		t.Fatalf("service sent a datagram with a bad signature: %q", b)
	}
	return d
}

// fakeProber is a scriptable Options.Probe.
type fakeProber struct {
	mu    sync.Mutex
	devs  map[string]protocol.DeviceInfo
	up    map[string]bool
	calls map[string]int
	gate  chan struct{} // when non-nil, probes wait for it to be closed
}

func newFakeProber() *fakeProber {
	return &fakeProber{
		devs:  make(map[string]protocol.DeviceInfo),
		up:    make(map[string]bool),
		calls: make(map[string]int),
	}
}

func (f *fakeProber) set(addr string, d protocol.DeviceInfo, up bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.devs[addr] = d
	f.up[addr] = up
}

func (f *fakeProber) setUp(addr string, up bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.up[addr] = up
}

func (f *fakeProber) setGate(ch chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gate = ch
}

func (f *fakeProber) callCounts() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]int, len(f.calls))
	for k, v := range f.calls {
		out[k] = v
	}
	return out
}

func (f *fakeProber) probe(ctx context.Context, addr string) (protocol.DeviceInfo, error) {
	f.mu.Lock()
	f.calls[addr]++
	gate := f.gate
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return protocol.DeviceInfo{}, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if d, ok := f.devs[addr]; ok && f.up[addr] {
		return d, nil
	}
	return protocol.DeviceInfo{}, fmt.Errorf("dial tcp %s: connect: connection refused", addr)
}
