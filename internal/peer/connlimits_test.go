package peer

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"chimeralink/internal/protocol"
)

// fakeListener hands out queued fake connections; Accept fails once the queue is empty.
type fakeListener struct{ queue []*fakeConn }

var errNoMoreConns = errors.New("no more connections")

func (f *fakeListener) Accept() (net.Conn, error) {
	if len(f.queue) == 0 {
		return nil, errNoMoreConns
	}
	c := f.queue[0]
	f.queue = f.queue[1:]
	return c, nil
}

func (f *fakeListener) Close() error   { return nil }
func (f *fakeListener) Addr() net.Addr { return &net.TCPAddr{} }

// fakeConn is an accepted connection from a chosen address that records Close and
// SetLinger.
type fakeConn struct {
	net.Conn // nil: only the methods below are used
	remote   net.Addr
	closes   int
	linger   int // -1: never set
}

func newFakeConn(ip string, port int) *fakeConn {
	return &fakeConn{remote: &net.TCPAddr{IP: net.ParseIP(ip), Port: port}, linger: -1}
}

func (c *fakeConn) RemoteAddr() net.Addr    { return c.remote }
func (c *fakeConn) Close() error            { c.closes++; return nil }
func (c *fakeConn) SetLinger(sec int) error { c.linger = sec; return nil }

// wasReset reports whether a fake connection was reset (closed once, linger 0).
func (c *fakeConn) wasReset() bool { return c.closes == 1 && c.linger == 0 }

// testLimitListener returns a limitListener over fl with the default limits, logging
// into *logs, on a clock that stands still until the test moves *now.
func testLimitListener(fl *fakeListener, logs *[]string) (l *limitListener, now *time.Time) {
	now = new(time.Time)
	*now = time.Unix(1_000_000, 0)
	l = newLimitListener(fl, maxConnsPerIP, maxConns, remoteIP, func(format string, args ...any) {
		*logs = append(*logs, fmt.Sprintf(format, args...))
	})
	l.now = func() time.Time { return *now }
	return l, now
}

// acceptFake queues a fake connection from ip:port and accepts it. It returns nil (and
// the fake) when the listener reset the connection instead of handing it out.
func acceptFake(t *testing.T, l *limitListener, fl *fakeListener, ip string, port int) (*limitedConn, *fakeConn) {
	t.Helper()
	fc := newFakeConn(ip, port)
	fl.queue = append(fl.queue, fc)
	c, err := l.Accept()
	if err == errNoMoreConns {
		return nil, fc
	}
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}
	return c.(*limitedConn), fc
}

// setConnLimits replaces connLimits for one test (call it before newEnv).
func setConnLimits(t *testing.T, c connLimitConfig) {
	t.Helper()
	old := connLimits
	connLimits = c
	t.Cleanup(func() { connLimits = old })
}

// logCapture collects a server's log lines (and passes them on to the test log).
type logCapture struct {
	t     *testing.T
	mu    sync.Mutex
	lines []string
}

func (c *logCapture) logf(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	c.mu.Lock()
	c.lines = append(c.lines, line)
	c.mu.Unlock()
	c.t.Log(line)
}

// has reports whether a logged line contains every one of parts.
func (c *logCapture) has(parts ...string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
lines:
	for _, l := range c.lines {
		for _, p := range parts {
			if !strings.Contains(l, p) {
				continue lines
			}
		}
		return true
	}
	return false
}

// heldConn is an idle connection on which a request was made.
type heldConn struct {
	c  *tls.Conn
	br *bufio.Reader
}

// hold opens a connection with dial, makes one GET /api/v1/info and leaves the
// connection open and idle.
func hold(dial func() (*tls.Conn, error)) (*heldConn, error) {
	c, err := dial()
	if err != nil {
		return nil, err
	}
	h := &heldConn{c: c, br: bufio.NewReader(c)}
	if !h.alive() {
		c.Close()
		return nil, errors.New("the first request on the connection failed")
	}
	return h, nil
}

// alive makes another request on the connection and reports whether it was answered.
func (h *heldConn) alive() bool {
	h.c.SetDeadline(time.Now().Add(5 * time.Second))
	defer h.c.SetDeadline(time.Time{})
	if _, err := fmt.Fprintf(h.c, "GET %s HTTP/1.1\r\nHost: peer\r\n\r\n", protocol.PathInfo); err != nil {
		return false
	}
	resp, err := http.ReadResponse(h.br, nil)
	if err != nil {
		return false
	}
	_, err = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return err == nil && resp.StatusCode == http.StatusOK
}

// The listener keeps at most maxConnsPerIP connections per remote IP and maxConns
// in total. A connection over a limit for which no room can be made (here every other
// connection is new and nobody made a request on it) is reset and closed at once
// (never handed to the server), that is logged at most once per interval, and closing
// a connection frees its place exactly once.
func TestLimitListenerLimits(t *testing.T) {
	fl := &fakeListener{}
	var logs []string
	l, _ := testLimitListener(fl, &logs)
	accept := func() net.Conn {
		t.Helper()
		c, err := l.Accept()
		if err != nil {
			t.Fatalf("Accept: %v", err)
		}
		return c
	}

	// One IP: the first maxConnsPerIP connections are accepted, the next ones refused,
	// while another IP still gets in.
	var fromA []*fakeConn
	for i := range maxConnsPerIP + 5 {
		fromA = append(fromA, newFakeConn("10.0.0.1", 1000+i))
	}
	fromB := newFakeConn("10.0.0.2", 2000)
	fl.queue = append(append(fl.queue, fromA...), fromB)
	var accepted []net.Conn
	for range maxConnsPerIP {
		accepted = append(accepted, accept())
	}
	connB := accept()
	if connB.RemoteAddr() != fromB.remote {
		t.Fatalf("accepted %v, want the connection from the other IP", connB.RemoteAddr())
	}
	if _, err := l.Accept(); err != errNoMoreConns {
		t.Fatalf("Accept with nothing queued: %v", err)
	}
	for i, c := range fromA {
		switch {
		case i < maxConnsPerIP && c.closes != 0:
			t.Errorf("connection %d within the limit was closed", i)
		case i >= maxConnsPerIP && !c.wasReset():
			t.Errorf("connection %d over the limit: closed %d times, linger %d (want reset and closed once)", i, c.closes, c.linger)
		}
	}
	if a, all := l.counts("10.0.0.1"); a != maxConnsPerIP || all != maxConnsPerIP+1 {
		t.Errorf("counts %d of %d, want %d of %d", a, all, maxConnsPerIP, maxConnsPerIP+1)
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "from 10.0.0.1 (at most 32 at a time); closing its new ones at once") {
		t.Errorf("log lines %q, want one about 10.0.0.1", logs)
	}

	// Closing one (twice) frees one place.
	accepted[0].Close()
	accepted[0].Close()
	if a, _ := l.counts("10.0.0.1"); a != maxConnsPerIP-1 {
		t.Errorf("%d connections counted after a double Close, want %d", a, maxConnsPerIP-1)
	}
	again, over := newFakeConn("10.0.0.1", 3000), newFakeConn("10.0.0.1", 3001)
	fl.queue = append(fl.queue, again, over)
	accepted[0] = accept()
	if _, err := l.Accept(); err != errNoMoreConns || again.closes != 0 || over.closes != 1 {
		t.Errorf("after a Close: %v, freed place closed %d times, next one closed %d times", err, again.closes, over.closes)
	}

	// In total: other IPs fill the listener up to maxConns; then even a new IP is
	// refused until a connection closes.
	accepted = append(accepted, connB)
	for i := 0; len(accepted) < maxConns; i++ {
		fl.queue = append(fl.queue, newFakeConn(fmt.Sprintf("10.1.%d.%d", i/250, i%250), 4000))
		accepted = append(accepted, accept())
	}
	if _, all := l.counts(""); all != maxConns {
		t.Fatalf("%d connections open, want %d", all, maxConns)
	}
	l.lastLog.Store(0) // allow the next log line now
	late := newFakeConn("10.2.0.1", 5000)
	fl.queue = append(fl.queue, late, late, late)
	if _, err := l.Accept(); err != errNoMoreConns || late.closes != 3 || late.linger != 0 {
		t.Errorf("over the total limit: %v, closed %d times, linger %d", err, late.closes, late.linger)
	}
	if len(logs) != 2 || !strings.Contains(logs[1], "too many connections (at most 1024 at a time); closing new ones at once") {
		t.Errorf("log lines %q, want a second one about the total", logs)
	}
	accepted[len(accepted)-1].Close()
	fl.queue = append(fl.queue, newFakeConn("10.2.0.1", 5001))
	accepted[len(accepted)-1] = accept()

	// A connection vouched for (a trusted device identified itself on it) stops counting
	// toward its IP's limit but not toward the total; vouching twice, or after Close,
	// changes nothing.
	lc := accepted[0].(*limitedConn) // from 10.0.0.1, which is at its limit
	lc.vouch()
	lc.vouch()
	if a, all := l.counts("10.0.0.1"); a != maxConnsPerIP-1 || all != maxConns {
		t.Errorf("after vouching: %d counted for 10.0.0.1, %d open; want %d and %d", a, all, maxConnsPerIP-1, maxConns)
	}
	lc.Close()
	lc.vouch()
	lc.markUntrusted()
	if a, all := l.counts("10.0.0.1"); a != maxConnsPerIP-1 || all != maxConns-1 {
		t.Errorf("after closing a vouched connection: %d counted for 10.0.0.1, %d open; want %d and %d", a, all, maxConnsPerIP-1, maxConns-1)
	}
	fl.queue = append(fl.queue, newFakeConn("10.0.0.1", 6000))
	accepted[0] = accept()

	// Everything closed: nothing is counted any more.
	for _, c := range accepted {
		c.Close()
	}
	if _, all := l.counts(""); all != 0 || len(l.byIP) != 0 {
		t.Errorf("after closing everything: %d open, %d IPs counted", all, len(l.byIP))
	}
}

// A connection over its IP's limit makes room for itself by resetting
// that IP's oldest unvouched connection that has been open for at least minEvictAge or
// on which a device that isn't trusted has made a request; the effective limit (256 for
// a recently trusted IP) is logged. A vouched connection is never reset.
func TestLimitListenerMakesRoomOnAnIP(t *testing.T) {
	fl := &fakeListener{}
	var logs []string
	l, now := testLimitListener(fl, &logs)
	start := *now
	lastLog := func() string {
		if len(logs) == 0 {
			return ""
		}
		return logs[len(logs)-1]
	}
	const ip = "10.0.0.1"
	var conns []*limitedConn
	var fakes []*fakeConn
	for i := range maxConnsPerIP {
		c, fc := acceptFake(t, l, fl, ip, 1000+i)
		if c == nil {
			t.Fatalf("connection %d refused", i)
		}
		conns, fakes = append(conns, c), append(fakes, fc)
	}
	untouched := func(i int) {
		t.Helper()
		if fakes[i].closes != 0 {
			t.Errorf("connection %d was closed", i)
		}
	}

	// Every connection of the IP is new and nobody made a request on any: no room.
	*now = start.Add(minEvictAge / 2)
	if c, fc := acceptFake(t, l, fl, ip, 2000); c != nil || !fc.wasReset() {
		t.Fatal("a newcomer got in while every connection of its IP is new")
	}
	if !strings.Contains(lastLog(), "from "+ip+" (at most 32 at a time); closing its new ones at once") {
		t.Errorf("log %q", lastLog())
	}

	// A connection on which an untrusted device made a request makes room at any age,
	// although older connections exist.
	conns[5].markUntrusted()
	conns[5].markUntrusted()
	l.lastLog.Store(0)
	if c, fc := acceptFake(t, l, fl, ip, 2001); c == nil || fc.closes != 0 {
		t.Fatal("a newcomer was refused although an untrusted device's connection could make room")
	}
	if !fakes[5].wasReset() {
		t.Errorf("connection 5: closed %d times, linger %d; want it reset", fakes[5].closes, fakes[5].linger)
	}
	untouched(0)
	if !strings.Contains(lastLog(), "from "+ip+" (at most 32 at a time); closing its oldest ones that no trusted device uses to make room") {
		t.Errorf("log %q", lastLog())
	}
	if from, all := l.counts(ip); from != maxConnsPerIP || all != maxConnsPerIP {
		t.Errorf("counts %d of %d after making room, want %d of %d", from, all, maxConnsPerIP, maxConnsPerIP)
	}
	conns[5].Close() // the server notices the reset: nothing changes
	if from, all := l.counts(ip); from != maxConnsPerIP || all != maxConnsPerIP {
		t.Errorf("counts %d of %d after closing a reset connection, want %d of %d", from, all, maxConnsPerIP, maxConnsPerIP)
	}

	// Once minEvictAge has passed, the oldest connection makes room.
	*now = start.Add(minEvictAge)
	if c, _ := acceptFake(t, l, fl, ip, 2002); c == nil {
		t.Fatal("a newcomer was refused although old connections could make room")
	}
	if !fakes[0].wasReset() {
		t.Errorf("the oldest connection: closed %d times, linger %d; want it reset", fakes[0].closes, fakes[0].linger)
	}
	untouched(1)

	// A trusted device identifies itself on the oldest open connection: it is vouched
	// for (no longer counted, never reset) and its IP may now have 256 connections.
	// Once those are open too, a newcomer resets the oldest unvouched connection, not
	// the older vouched one, and the log states the raised limit.
	conns[1].vouch()
	for i := 0; ; i++ {
		if from, _ := l.counts(ip); from == maxConnsPerTrustedIP {
			break
		}
		if c, _ := acceptFake(t, l, fl, ip, 3000+i); c == nil {
			t.Fatalf("connection %d of a trusted IP refused", i)
		}
	}
	l.lastLog.Store(0)
	if c, _ := acceptFake(t, l, fl, ip, 4000); c == nil {
		t.Fatal("a newcomer was refused on a trusted IP")
	}
	untouched(1)
	if !fakes[2].wasReset() {
		t.Errorf("the oldest unvouched connection: closed %d times; want it reset", fakes[2].closes)
	}
	if !strings.Contains(lastLog(), "from "+ip+" (at most 256 at a time); closing its oldest ones") {
		t.Errorf("log %q, want the raised limit", lastLog())
	}
	if from, _ := l.counts(ip); from != maxConnsPerTrustedIP {
		t.Errorf("%d connections counted, want %d", from, maxConnsPerTrustedIP)
	}
}

// When all connections are taken, a newcomer resets the oldest
// connection that may make room from the IP with the most unvouched connections
// among those that have one (between IPs with as many, the older candidate). Vouched
// connections are never reset; with nothing to reset, the newcomer is.
func TestLimitListenerMakesRoomInTheTotal(t *testing.T) {
	fl := &fakeListener{}
	var logs []string
	l, now := testLimitListener(fl, &logs)
	l.total = 10
	start := *now
	lastLog := func() string { return logs[len(logs)-1] }
	type conn struct {
		c  *limitedConn
		fc *fakeConn
	}
	open := func(ip string, n int, at time.Duration) (out []conn) {
		t.Helper()
		*now = start.Add(at)
		for i := range n {
			c, fc := acceptFake(t, l, fl, ip, 1000+i)
			if c == nil {
				t.Fatalf("connection %d from %s refused", i, ip)
			}
			out = append(out, conn{c, fc})
		}
		return out
	}
	b := open("10.0.0.2", 4, 0)
	c := open("10.0.0.3", 3, 100*time.Millisecond)
	d := open("10.0.0.4", 2, 200*time.Millisecond)
	open("10.0.0.5", 1, 300*time.Millisecond)
	for _, x := range d {
		x.c.vouch() // a trusted device's: still counted in the total
	}
	if _, all := l.counts(""); all != 10 {
		t.Fatalf("%d connections open, want 10", all)
	}
	const z = "10.0.0.9"
	newcomer := func(at time.Duration, port int) bool {
		t.Helper()
		*now = start.Add(at)
		l.lastLog.Store(0)
		x, _ := acceptFake(t, l, fl, z, port)
		return x != nil
	}

	// Everything is new and nobody made a request: the newcomer is refused.
	if newcomer(time.Second, 1) {
		t.Fatal("a newcomer got in although no connection could make room")
	}
	if !strings.Contains(lastLog(), "too many connections (at most 10 at a time); closing new ones at once") {
		t.Errorf("log %q", lastLog())
	}

	// A connection an untrusted device used makes room, from 10.0.0.3, although
	// 10.0.0.2 has more connections (none of which may be reset yet).
	c[1].c.markUntrusted()
	if !newcomer(time.Second, 2) || !c[1].fc.wasReset() || b[0].fc.closes != 0 {
		t.Fatalf("an untrusted device's connection did not make room (closed %d times)", c[1].fc.closes)
	}
	if !strings.Contains(lastLog(), "too many connections (at most 10 at a time); closing the oldest ones that no trusted device uses from the addresses with the most (now 10.0.0.3) to make room") {
		t.Errorf("log %q", lastLog())
	}

	// Once minEvictAge has passed: 10.0.0.2 has the most connections and gives up its
	// oldest ones.
	for i, at := range []time.Duration{2 * time.Second, 2 * time.Second} {
		if !newcomer(at, 10+i) || !b[i].fc.wasReset() {
			t.Fatalf("newcomer %d: 10.0.0.2's connection %d was not reset", i, i)
		}
	}
	// Now 10.0.0.9 has the most (3), but all of them are new; 10.0.0.2 and 10.0.0.3
	// have 2 each: 10.0.0.2's candidate is the older one.
	if !newcomer(2500*time.Millisecond, 20) || !b[2].fc.wasReset() || c[0].fc.closes != 0 {
		t.Fatalf("between IPs with as many connections, the older candidate was not reset")
	}
	for i, x := range d {
		if x.fc.closes != 0 {
			t.Errorf("vouched connection %d was closed", i)
		}
	}
	if _, all := l.counts(""); all != 10 {
		t.Errorf("%d connections open, want 10", all)
	}
}

// A flood of connections from one IP that each make
// one cheap request and then stay idle. Every new connection gets in by resetting the
// IP's oldest one, so the server keeps only the newest maxConnsPerIP of them and its
// goroutines and file descriptors stay bounded; the reset ones fail their next request.
func TestConnFloodFromOneIPKeepsItsNewest(t *testing.T) {
	quietServers(t)
	logs := &logCapture{t: t}
	e := newEnvLogged(t, logs.logf)
	evil := newIdentity(t)
	const key = "127.0.0.1"
	fdsBefore := openFDs()
	const attempts = 100
	var held []*heldConn
	start := time.Now()
	for i := range attempts {
		h, err := hold(func() (*tls.Conn, error) { return tryDial(t, e.addr, evil) })
		if err != nil {
			t.Fatalf("connection %d: %v", i, err)
		}
		held = append(held, h)
		if from, _ := e.conns(key); from > maxConnsPerIP {
			t.Fatalf("%d connections counted from one IP", from)
		}
	}
	took := time.Since(start)
	if took > 10*time.Second {
		t.Errorf("the flood took %v", took)
	}
	if from, all := e.conns(key); from != maxConnsPerIP || all != maxConnsPerIP {
		t.Errorf("server counts %d connections from %s, %d in all; want %d", from, key, all, maxConnsPerIP)
	}
	var dead, live int
	for i, h := range held {
		switch ok := h.alive(); {
		case ok && i < attempts-maxConnsPerIP:
			t.Errorf("old connection %d still works", i)
		case !ok && i >= attempts-maxConnsPerIP:
			t.Errorf("new connection %d was reset", i)
		case ok:
			live++
		default:
			dead++
			h.c.Close()
		}
	}
	waitFor(t, "the reset connections' goroutines to end", func() bool { return goroutinesIn("net/http.(*conn).serve") <= maxConnsPerIP })
	if fdsBefore >= 0 {
		// Both ends of each live connection, plus a little slack.
		if grew := openFDs() - fdsBefore; grew > 2*maxConnsPerIP+8 {
			t.Errorf("%d more file descriptors open after %d attempts, want at most about %d", grew, attempts, 2*maxConnsPerIP)
		}
	}
	if !logs.has("too many connections from 127.0.0.1 (at most 32 at a time); closing its oldest ones that no trusted device uses to make room") {
		t.Error("making room was not logged")
	}
	t.Logf("%d attempts in %v: %d live, %d reset", attempts, took.Round(time.Millisecond), live, dead)

	// The real client gets in too.
	if _, err := e.c.Info(context.Background(), e.addr, e.server.ID); err != nil {
		t.Errorf("Info during the flood: %v", err)
	}
	for _, h := range held {
		h.c.Close()
	}
	e.c.CloseIdle()
	waitFor(t, "all connections to be closed", func() bool { _, all := e.conns(key); return all == 0 })
}

// ghostOffer sends the headers of an offer and a 2-byte body on a new connection made
// by dial, as an attacker would. It returns the connection (or the dial error).
func ghostOffer(t *testing.T, dial func() (*tls.Conn, error)) (*tls.Conn, error) {
	t.Helper()
	c, err := dial()
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: peer\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}", protocol.PathTransfers)
	return c, nil
}

// An IP whose read slot is held by a slow
// offer may have only maxOfferWaitersPerIP more offers waiting for a slot (the server
// cannot notice that their senders hung up). Every further offer is answered busy at
// once with its body unread, so a flood of offers that hang up right away (here from
// another IP while the untrusted pool is full) keeps the server's waiters,
// connections, goroutines and file descriptors bounded.
func TestGhostOffersBeyondTheWaitingLimitAreBusyAtOnce(t *testing.T) {
	shrink(t, map[*time.Duration]time.Duration{
		&untrustedOfferWait: 3 * time.Second, &untrustedOfferIdle: time.Minute, &drainTimeout: 200 * time.Millisecond,
	})
	quietServers(t)
	ips := installFakeIPs(t)
	e := newEnv(t)
	evil := newIdentity(t)
	const slow, other, flood = "10.0.0.1", "10.0.0.2", "127.0.0.1"
	dialSlow := func() (*tls.Conn, error) { return ips.dialFrom(t, e.addr, evil, slow) }

	// A slow offer holds the read slot of 10.0.0.1, another one (from 10.0.0.2) the
	// rest of the untrusted pool.
	for _, ip := range []string{slow, other} {
		c, err := ips.dialFrom(t, e.addr, evil, ip)
		if err != nil {
			t.Fatal(err)
		}
		startOffer(t, c, protocol.MaxOfferBytes-1)
	}
	waitFor(t, "the untrusted read slots to be taken", func() bool { _, u := e.slots(); return u == maxUntrustedOfferReads })

	// The first few ghost offers from 10.0.0.1 wait for a slot...
	for range maxOfferWaitersPerIP {
		if _, err := ghostOffer(t, dialSlow); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "ghost offers to wait for a slot", func() bool { return e.waiters(slow) == maxOfferWaitersPerIP })

	// ...every further one is answered busy at once.
	for i := range 10 {
		c, err := ghostOffer(t, dialSlow)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		resp, out := readOfferAnswer(t, c, nil, 5*time.Second)
		if d := time.Since(start); d > time.Second {
			t.Errorf("ghost offer %d answered after %v, want at once", i, d)
		}
		if resp.StatusCode != http.StatusOK || out.Status != protocol.StatusBusy || out.Reason != "" || out.Token != "" || !resp.Close {
			t.Errorf("ghost offer %d: %d %+v close=%v, want 200 busy (no reason) and a closed connection", i, resp.StatusCode, out, resp.Close)
		}
		c.Close()
		if w := e.waiters(slow); w != maxOfferWaitersPerIP {
			t.Errorf("%d offers waiting, want %d", w, maxOfferWaitersPerIP)
		}
	}

	// A flood of ghost offers that hang up at once, from 127.0.0.1.
	fdsBefore := openFDs()
	const dialers = 16
	floodEnd := time.Now().Add(1500 * time.Millisecond)
	var sent, refused atomic.Int64
	var peakConns, peakWaiters, peakServing, peakFDs atomic.Int64
	raise := func(p *atomic.Int64, v int64) {
		for {
			old := p.Load()
			if v <= old || p.CompareAndSwap(old, v) {
				return
			}
		}
	}
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		for time.Now().Before(floodEnd) {
			from, _ := e.conns(flood)
			raise(&peakConns, int64(from))
			raise(&peakWaiters, int64(e.waiters(flood)))
			raise(&peakServing, int64(goroutinesIn("net/http.(*conn).serve")))
			raise(&peakFDs, int64(openFDs()))
			time.Sleep(20 * time.Millisecond)
		}
	}()
	var wg sync.WaitGroup
	for range dialers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(floodEnd) {
				c, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp4", e.addr, rawTLSConfig(evil))
				if err != nil {
					refused.Add(1)
					continue
				}
				fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: peer\r\nContent-Length: 2\r\n\r\n{}", protocol.PathTransfers)
				c.Close()
				sent.Add(1)
			}
		}()
	}
	wg.Wait()
	<-sampled
	t.Logf("flood: %d ghost offers sent, %d connections refused; peak %d connections, %d waiting, %d serving goroutines, %d fds (%d before)",
		sent.Load(), refused.Load(), peakConns.Load(), peakWaiters.Load(), peakServing.Load(), peakFDs.Load(), fdsBefore)
	if sent.Load() < 50 {
		t.Errorf("only %d ghost offers were sent", sent.Load())
	}
	if p := peakWaiters.Load(); p > maxOfferWaitersPerIP {
		t.Errorf("%d offers waited for a slot at once, want at most %d", p, maxOfferWaitersPerIP)
	}
	if p := peakConns.Load(); p > maxConnsPerIP {
		t.Errorf("%d connections open from one IP, want at most %d", p, maxConnsPerIP)
	}
	// The flooding IP's connections, the two slow offers and 10.0.0.1's waiting ghosts,
	// plus reset connections whose goroutines are just ending.
	if p, limit := peakServing.Load(), int64(maxConnsPerIP+maxUntrustedOfferReads+maxOfferWaitersPerIP+dialers); p > limit {
		t.Errorf("%d connection goroutines on the server, want at most %d", p, limit)
	}
	if fdsBefore >= 0 {
		// The server's connections plus the dialers' own, plus a little slack.
		if grew := peakFDs.Load() - int64(fdsBefore); grew > maxConnsPerIP+2*dialers+8 {
			t.Errorf("%d more file descriptors open during the flood", grew)
		}
	}

	// The waiting ones give up after their wait; then only the slow offers remain.
	waitFor(t, "the ghosts to be gone", func() bool {
		fromSlow, _ := e.conns(slow)
		fromFlood, _ := e.conns(flood)
		return e.waiters(slow) == 0 && e.waiters(flood) == 0 && fromSlow == 1 && fromFlood == 0
	})
	if n := e.h.offersFrom(evil.ID); n != 0 {
		t.Errorf("%d ghost offers reached the handler", n)
	}
}

// While one untrusted IP floods the server (its read slot held, its waiters full
// and all its connections open), a trusted device and an untrusted device on other
// IPs are served at once; the flooding IP's new connections only replace its own.
func TestTrustedSenderGetsThroughDuringFlood(t *testing.T) {
	shrink(t, map[*time.Duration]time.Duration{&untrustedOfferWait: 30 * time.Second, &untrustedOfferIdle: time.Minute})
	ips := installFakeIPs(t)
	e := newEnv(t)
	e.h.trusted = func(id string) bool { return id == e.client.ID }
	evil := newIdentity(t)
	const flood = "10.66.0.1"
	dial := func() (*tls.Conn, error) { return ips.dialFrom(t, e.addr, evil, flood) }

	for range maxOfferReadsPerIP {
		c, err := dial()
		if err != nil {
			t.Fatal(err)
		}
		startOffer(t, c, 1_000_000)
	}
	waitFor(t, "the flooding IP's read slots to be taken", func() bool { _, u := e.slots(); return u == maxOfferReadsPerIP })
	for range maxOfferWaitersPerIP {
		if _, err := ghostOffer(t, dial); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "offers from the flooding IP to wait", func() bool { return e.waiters(flood) == maxOfferWaitersPerIP })
	for opened := maxOfferReadsPerIP + maxOfferWaitersPerIP; opened < maxConnsPerIP; opened++ {
		if _, err := hold(dial); err != nil {
			t.Fatal(err)
		}
	}
	if from, _ := e.conns(flood); from != maxConnsPerIP {
		t.Fatalf("the server counts %d connections from the flooding IP, want %d", from, maxConnsPerIP)
	}

	// A trusted device elsewhere (127.0.0.1) is served at once...
	start := time.Now()
	resp, err := e.c.Offer(context.Background(), e.addr, e.server.ID, &protocol.Offer{TransferID: protocol.NewID()})
	if err != nil || resp.Status != protocol.StatusAccepted {
		t.Fatalf("trusted offer during the flood: %+v, %v", resp, err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("trusted offer took %v", d)
	}
	if _, err := e.c.Info(context.Background(), e.addr, e.server.ID); err != nil {
		t.Errorf("trusted Info during the flood: %v", err)
	}
	// ...and so is an untrusted one.
	oc := NewClient(newIdentity(t))
	defer oc.CloseIdle()
	start = time.Now()
	if r, err := oc.Offer(context.Background(), e.addr, e.server.ID, &protocol.Offer{TransferID: protocol.NewID()}); err != nil || r.Status != protocol.StatusAccepted {
		t.Errorf("untrusted offer from another IP during the flood: %+v, %v", r, err)
	} else if d := time.Since(start); d > time.Second {
		t.Errorf("untrusted offer from another IP took %v", d)
	}

	// More connections from the flooding IP replace its own oldest ones.
	for i := range 5 {
		if _, err := hold(dial); err != nil {
			t.Fatalf("connection %d over the flooding IP's limit: %v", i, err)
		}
		if from, _ := e.conns(flood); from != maxConnsPerIP {
			t.Errorf("the server counts %d connections from the flooding IP, want %d", from, maxConnsPerIP)
		}
	}
}

// A program that isn't trusted, on a trusted
// device's IP address (another account on that computer, or a VM or container behind
// it), holds all of that IP's places, and then all of its raised places (256, once the
// trusted device has identified itself there). The trusted device's new connections
// still get in, each by resetting one of the program's, and its offers are answered at
// once; the log states the limit in effect.
func TestTrustedDeviceGetsInOnAFloodedIP(t *testing.T) {
	quietServers(t)
	logs := &logCapture{t: t}
	e := newEnvLogged(t, logs.logf)
	e.h.trusted = func(id string) bool { return id == e.client.ID }
	evil := newIdentity(t)
	const key = "127.0.0.1" // shared by the program and the trusted device
	var held []*heldConn
	fill := func(n int) {
		t.Helper()
		for from, _ := e.conns(key); from < n; from, _ = e.conns(key) {
			h, err := hold(func() (*tls.Conn, error) { return tryDial(t, e.addr, evil) })
			if err != nil {
				t.Fatalf("the program's connection %d: %v", len(held), err)
			}
			held = append(held, h)
		}
	}
	send := func(what string) {
		t.Helper()
		e.c.CloseIdle()
		start := time.Now()
		resp, err := e.c.Offer(context.Background(), e.addr, e.server.ID, &protocol.Offer{TransferID: protocol.NewID()})
		if err != nil || resp.Status != protocol.StatusAccepted {
			t.Fatalf("trusted offer %s: %+v, %v", what, resp, err)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("trusted offer %s took %v", what, d)
		}
	}

	fill(maxConnsPerIP)
	send("while a program on its IP holds all 32 places")
	if !logs.has("too many connections from 127.0.0.1 (at most 32 at a time); closing its oldest ones that no trusted device uses to make room") {
		t.Error("making room on the IP was not logged")
	}
	if from, _ := e.conns(key); from != maxConnsPerIP-1 {
		t.Errorf("%d unvouched connections counted, want %d (one made room)", from, maxConnsPerIP-1)
	}

	fill(maxConnsPerTrustedIP) // the trusted device identified itself: its IP has 256 places
	e.srv.ln.lastLog.Store(0)
	send("while a program on its IP holds all 256 places")
	if !logs.has("too many connections from 127.0.0.1 (at most 256 at a time); closing its oldest ones") {
		t.Error("the raised limit was not logged")
	}
	if from, _ := e.conns(key); from > maxConnsPerTrustedIP {
		t.Errorf("%d unvouched connections counted, want at most %d", from, maxConnsPerTrustedIP)
	}
	for _, h := range held {
		h.c.Close()
	}
}

// With a smaller total than the real one: a host with many
// addresses holds every connection the server keeps (each made one request). A trusted
// device's new connection gets in at once by resetting the oldest connection of the
// address with the most, and so does an untrusted device's; the total never grows.
func TestTrustedDeviceGetsInWhenAllPlacesAreTaken(t *testing.T) {
	quietServers(t)
	const addrs, per = 3, 16
	setConnLimits(t, connLimitConfig{perIP: maxConnsPerIP, total: addrs * per, evictAge: minEvictAge})
	ips := installFakeIPs(t)
	logs := &logCapture{t: t}
	e := newEnvLogged(t, logs.logf)
	e.h.trusted = func(id string) bool { return id == e.client.ID }
	evil := newIdentity(t)
	var held []*heldConn
	for i := range addrs {
		ip := fmt.Sprintf("10.77.0.%d", i+1)
		for range per {
			h, err := hold(func() (*tls.Conn, error) { return ips.dialFrom(t, e.addr, evil, ip) })
			if err != nil {
				t.Fatal(err)
			}
			held = append(held, h)
		}
	}
	if _, all := e.conns(""); all != addrs*per {
		t.Fatalf("%d connections open, want %d", all, addrs*per)
	}

	start := time.Now()
	resp, err := e.c.Offer(context.Background(), e.addr, e.server.ID, &protocol.Offer{TransferID: protocol.NewID()})
	if err != nil || resp.Status != protocol.StatusAccepted {
		t.Fatalf("trusted offer while all places are taken: %+v, %v", resp, err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("trusted offer took %v", d)
	}
	if !logs.has("too many connections (at most 48 at a time); closing the oldest ones that no trusted device uses from the addresses with the most (now 10.77.0.1) to make room") {
		t.Error("making room in the total was not logged")
	}
	if held[0].alive() {
		t.Error("the oldest connection of the first address was not reset")
	}
	oc := NewClient(newIdentity(t))
	defer oc.CloseIdle()
	if r, err := oc.Offer(context.Background(), e.addr, e.server.ID, &protocol.Offer{TransferID: protocol.NewID()}); err != nil || r.Status != protocol.StatusAccepted {
		t.Errorf("untrusted offer while all places are taken: %+v, %v", r, err)
	}
	if _, all := e.conns(""); all != addrs*per {
		t.Errorf("%d connections open, want %d", all, addrs*per)
	}
	for _, h := range held {
		h.c.Close()
	}
}

// A trusted device's new connection is not reset to make room while it is starting
// (younger than minEvictAge, no request yet), even when it is the oldest one on its
// flooded IP; once it has made a request it is vouched for.
func TestStartingConnectionIsNotReset(t *testing.T) {
	quietServers(t)
	// A long protection, so a slow machine cannot outlast it.
	setConnLimits(t, connLimitConfig{perIP: maxConnsPerIP, total: maxConns, evictAge: time.Minute})
	e := newEnv(t)
	e.h.trusted = func(id string) bool { return id == e.client.ID }
	evil := newIdentity(t)
	const key = "127.0.0.1"
	starting := dialRaw(t, e.addr, e.client) // no request yet
	waitFor(t, "the connection to be counted", func() bool { from, _ := e.conns(key); return from == 1 })
	var held []*heldConn
	for i := range maxConnsPerIP + 10 {
		h, err := hold(func() (*tls.Conn, error) { return tryDial(t, e.addr, evil) })
		if err != nil {
			t.Fatalf("the program's connection %d: %v", i, err)
		}
		held = append(held, h)
	}
	if from, _ := e.conns(key); from != maxConnsPerIP {
		t.Fatalf("%d connections counted, want %d", from, maxConnsPerIP)
	}
	trusted := &heldConn{c: starting, br: bufio.NewReader(starting)}
	if !trusted.alive() {
		t.Fatal("the trusted device's starting connection was reset")
	}
	if from, _ := e.conns(key); from != maxConnsPerIP-1 {
		t.Errorf("%d connections counted after the trusted device identified itself, want %d", from, maxConnsPerIP-1)
	}
	live := 0
	for _, h := range held {
		if h.alive() {
			live++
		}
	}
	if live != maxConnsPerIP-1 {
		t.Errorf("%d of the program's connections are open, want %d", live, maxConnsPerIP-1)
	}
}

// Connections on which a trusted device identified itself stop counting toward its
// IP's limit (before that, its connections count like anyone's), so a busy trusted
// device is not refused because of connections the server is still closing. Here each
// upload is cut short by the handler, so net/http holds every connection for a while
// after the answer: far more than maxConnsPerIP of them are open at once, and none of
// the uploads is refused.
func TestTrustedConnectionsDontCountTowardTheirIP(t *testing.T) {
	quietServers(t)
	// New connections on which nobody made a request make no room for others here.
	setConnLimits(t, connLimitConfig{perIP: maxConnsPerIP, total: maxConns, evictAge: time.Minute})
	e := newEnv(t)
	trustedID := e.client.ID
	e.h.trusted = func(id string) bool { return id == trustedID }
	const key = "127.0.0.1"
	e.h.upload = func(_ context.Context, _, _, _ string, body io.Reader, _ int64) (int, protocol.UploadResponse) {
		io.CopyN(io.Discard, body, 1024) // then stop reading: the rest stays unread
		return http.StatusConflict, protocol.UploadResponse{Status: protocol.StatusCancelled, Reason: "Cancelled by Server"}
	}
	const uploads = 2 * maxConnsPerIP
	payload := make([]byte, 1<<20)
	peak := 0
	for i := range uploads {
		resp, err := e.c.Upload(context.Background(), e.addr, e.server.ID, protocol.NewID(), "t", bytes.NewReader(payload), int64(len(payload)))
		if err != nil || resp.Status != protocol.StatusCancelled {
			t.Fatalf("upload %d: %+v, %v", i, resp, err)
		}
		if g := goroutinesIn("net/http.(*conn).serve"); g > peak {
			peak = g
		}
	}
	from, all := e.conns(key)
	t.Logf("%d uploads cut short: up to %d server connections at once; now %d counted for %s, %d open", uploads, peak, from, key, all)
	if peak <= maxConnsPerIP {
		t.Logf("note: only %d connections were open at once (the test means to exceed %d)", peak, maxConnsPerIP)
	}
	if from != 0 {
		t.Errorf("%d of the trusted device's connections count toward its IP", from)
	}

	// Before a trusted device has made a request on them, its connections count. (The
	// device identified itself above, which raised its IP's limit for trustedIPTTL;
	// TestTrustedIPMayOpenMoreConnections covers that, so let it expire here.)
	e.c.CloseIdle()
	waitFor(t, "the connections to close", func() bool { _, all := e.conns(key); return all == 0 })
	e.srv.ln.mu.Lock()
	clear(e.srv.ln.trusted)
	e.srv.ln.mu.Unlock()
	var silent []*tls.Conn
	for range maxConnsPerIP {
		silent = append(silent, dialRaw(t, e.addr, e.client))
	}
	if _, err := tryDial(t, e.addr, e.client); err == nil {
		t.Errorf("connection %d of a device that has not identified itself was accepted", maxConnsPerIP+1)
	}
	// A request identifies it: that place is free again, while the total still counts it.
	fmt.Fprintf(silent[0], "GET %s HTTP/1.1\r\nHost: peer\r\n\r\n", protocol.PathInfo)
	resp, err := http.ReadResponse(bufio.NewReader(silent[0]), nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("info on a silent connection: %v", err)
	}
	resp.Body.Close()
	if from, all := e.conns(key); from != maxConnsPerIP-1 || all != maxConnsPerIP {
		t.Errorf("after one request: %d counted for %s, %d open; want %d and %d", from, key, all, maxConnsPerIP-1, maxConnsPerIP)
	}
	if _, err := tryDial(t, e.addr, e.client); err != nil {
		t.Errorf("connection after a place was freed: %v", err)
	}
	// (An untrusted device's connections keep counting after their requests: see
	// TestConnFloodFromOneIPKeepsItsNewest.)
}

// The server drops idle kept-alive connections after 30 s, and the client drops
// its own idle connections earlier, so it never sends a request onto a connection the
// server is closing.
func TestIdleTimeouts(t *testing.T) {
	e := newEnv(t)
	if got := e.srv.srv.IdleTimeout; got != 30*time.Second {
		t.Errorf("server IdleTimeout %v, want 30s", got)
	}
	for _, tr := range []*http.Transport{e.c.transport(e.server.ID), e.c.transport("")} {
		if tr.IdleConnTimeout != 25*time.Second || tr.IdleConnTimeout >= e.srv.srv.IdleTimeout {
			t.Errorf("client IdleConnTimeout %v, want 25s (below the server's %v)", tr.IdleConnTimeout, e.srv.srv.IdleTimeout)
		}
	}
}

// An IP on which a trusted device identified itself may open maxConnsPerTrustedIP new
// connections at a time for trustedIPTTL (a trusted device starting many transfers at
// once opens a burst of connections before it can identify itself on them); other IPs
// keep maxConnsPerIP, and the raised limit expires.
func TestTrustedIPMayOpenMoreConnections(t *testing.T) {
	fl := &fakeListener{}
	l := newLimitListener(fl, maxConnsPerIP, maxConns, remoteIP, func(string, ...any) {})
	now := time.Unix(1_000_000, 0)
	l.now = func() time.Time { return now }
	l.evictAge = 24 * time.Hour // no connection makes room here: see TestLimitListenerMakesRoomOnAnIP
	acceptFrom := func(ip string, n int) (accepted int) {
		t.Helper()
		for i := range n {
			fl.queue = append(fl.queue, newFakeConn(ip, 5000+i))
		}
		for {
			c, err := l.Accept()
			if err != nil {
				return accepted
			}
			if c.RemoteAddr().(*net.TCPAddr).IP.String() == ip {
				accepted++
			}
		}
	}

	// Before any trusted request: the usual per-IP limit.
	first := newFakeConn("10.0.0.7", 4999)
	fl.queue = append(fl.queue, first)
	c0, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	if got := acceptFrom("10.0.0.7", maxConnsPerIP+10); got != maxConnsPerIP-1 {
		t.Fatalf("unknown IP: %d more accepted, want %d", got, maxConnsPerIP-1)
	}

	// A trusted device identifies itself on one connection: its IP may now open up to
	// maxConnsPerTrustedIP unidentified connections at a time; another IP may not.
	c0.(*limitedConn).vouch()
	if got := acceptFrom("10.0.0.7", maxConnsPerTrustedIP+10); got != maxConnsPerTrustedIP-(maxConnsPerIP-1) {
		t.Fatalf("trusted IP: %d more accepted, want %d", got, maxConnsPerTrustedIP-(maxConnsPerIP-1))
	}
	if got := acceptFrom("10.0.0.8", maxConnsPerIP+10); got != maxConnsPerIP {
		t.Fatalf("other IP: %d accepted, want %d", got, maxConnsPerIP)
	}

	// The raised limit expires.
	now = now.Add(trustedIPTTL + time.Second)
	if got := acceptFrom("10.0.0.7", 10); got != 0 {
		t.Fatalf("after the TTL: %d accepted while %d are open, want 0", got, maxConnsPerTrustedIP)
	}
}
