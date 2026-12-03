package peer

import (
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// maxConnsPerIP and maxConns bound the TCP connections the server keeps open from
	// one remote IP address and in total. They are enforced as connections are
	// accepted, before the TLS handshake, so a flood of connections cannot pile up
	// goroutines, TLS state and file descriptors.
	//
	// A connection that would exceed a limit makes room for itself instead of being
	// turned away: the server resets the oldest connection that no trusted device uses
	// and that can no longer turn out to be a trusted device's (see minEvictAge) — from
	// the newcomer's own IP for the per-IP limit; for the total, from the IP with the
	// most unvouched connections among the IPs that have such a connection. Only when
	// there is none is the newcomer itself reset. A trusted device's new connection
	// therefore gets in even while the limits are full; once it has identified itself
	// it is never reset.
	//
	// A connection on which a trusted device has identified itself is "vouched": it
	// stops counting toward its IP's limit (it still counts toward the total), so a
	// busy trusted device is never refused because of connections the server is still
	// closing. An IP on which a trusted device identified itself within trustedIPTTL
	// may also open maxConnsPerTrustedIP new connections at a time: a trusted device
	// that starts many transfers at once opens a burst of connections before it can
	// identify itself on them.
	maxConnsPerIP        = 32
	maxConnsPerTrustedIP = 256
	trustedIPTTL         = 10 * time.Minute
	maxConns             = 1024
	// minEvictAge: a connection on which nobody has made a request yet may be reset to
	// make room only once it has been open this long, so a trusted device's new
	// connection can finish its TLS handshake and identify itself first. A connection
	// on which a device that isn't trusted has made a request may be reset at any age.
	minEvictAge = 2 * time.Second
	// maxTrustedIPs bounds the remembered trusted IPs (expired ones are dropped
	// first; beyond it no new IP is remembered).
	maxTrustedIPs = 1024
	// connLogInterval is the least time between two log lines about connections
	// over a limit.
	connLogInterval = 30 * time.Second
)

// connLimits are the limits a Server's listener enforces: a variable so tests can
// shrink them; a Server copies it when it is created.
var connLimits = connLimitConfig{perIP: maxConnsPerIP, total: maxConns, evictAge: minEvictAge}

// connLimitConfig holds the connection limits of a limitListener.
type connLimitConfig struct {
	perIP, total int
	evictAge     time.Duration
}

// limitListener wraps the server's TCP listener and keeps at most perIP unvouched
// connections per remote IP address (perIPTrusted for a recently trusted one) and
// total connections in all, resetting old unvouched connections to make room for new
// ones (see maxConnsPerIP). Accept only returns connections within the limits;
// closing one frees its place.
type limitListener struct {
	net.Listener
	perIP, total int
	key          func(remoteAddr string) string // remote "ip:port" → IP key
	logf         func(format string, args ...any)

	perIPTrusted int              // per-IP limit for keys in trusted
	evictAge     time.Duration    // minEvictAge (tests)
	now          func() time.Time // clock (tests)

	mu      sync.Mutex
	open    int                  // connections handed out and not closed yet
	byIP    map[string]*ipConns  // unvouched connections per key (keys without any are removed)
	trusted map[string]time.Time // keys a trusted device recently identified itself on → until

	lastLog atomic.Int64 // unix nanoseconds of the last log line about the limits
}

// ipConns lists the open unvouched connections from one IP key, oldest first.
type ipConns struct {
	n          int // connections in the list
	untrusted  int // of those, how many a device that isn't trusted has made a request on
	head, tail *limitedConn
}

func newLimitListener(ln net.Listener, perIP, total int, key func(string) string, logf func(string, ...any)) *limitListener {
	return &limitListener{Listener: ln, perIP: perIP, total: total, key: key, logf: logf,
		perIPTrusted: max(perIP, maxConnsPerTrustedIP), evictAge: minEvictAge, now: time.Now,
		byIP: make(map[string]*ipConns), trusted: make(map[string]time.Time)}
}

// Accept waits for the next connection within the limits, resetting an old unvouched
// connection to make room for it where needed. A connection for which no room can be
// made is reset at once and never returned.
func (l *limitListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		key := ""
		if a := c.RemoteAddr(); a != nil {
			key = l.key(a.String())
		}
		lc := &limitedConn{Conn: c, l: l, key: key}
		victim, ev := l.take(lc)
		if victim != nil {
			reset(victim.Conn)
		}
		if ev.limit > 0 {
			l.logLimit(ev)
		}
		if ev.refused {
			reset(c)
			continue
		}
		return lc, nil
	}
}

// limitEvent describes a connection that met a limit.
type limitEvent struct {
	limit   int    // the limit that was reached (0: none); the effective one for a per-IP limit
	perIP   bool   // the per-IP limit (else the total)
	key     string // the newcomer's IP key
	evicted string // the IP key of the connection reset to make room ("" if none)
	refused bool   // no room could be made: the newcomer is reset
}

// take admits c, first choosing a connection to reset (victim, already no longer
// counted) when a limit is reached. ev says which limit was reached, if any, and
// whether c must be refused.
func (l *limitListener) take(c *limitedConn) (victim *limitedConn, ev limitEvent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	limit := l.perIP
	if until, ok := l.trusted[c.key]; ok {
		if now.Before(until) {
			limit = l.perIPTrusted
		} else {
			delete(l.trusted, c.key)
		}
	}
	switch ip := l.byIP[c.key]; {
	case ip != nil && ip.n >= limit:
		ev = limitEvent{limit: limit, perIP: true, key: c.key}
		victim = ip.evictable(now, l.evictAge)
	case l.open >= l.total:
		ev = limitEvent{limit: l.total, key: c.key}
		victim = l.busiestLocked(now)
	}
	if ev.limit > 0 {
		if victim == nil {
			ev.refused = true
			return nil, ev
		}
		ev.evicted = victim.key
		l.releaseLocked(victim)
	}
	l.addLocked(c, now)
	return victim, ev
}

// evictable returns the oldest connection in ip that may be reset to make room: one
// on which a device that isn't trusted has made a request, or one open for at least
// minAge. It returns nil if there is none.
func (ip *ipConns) evictable(now time.Time, minAge time.Duration) *limitedConn {
	for c := ip.head; c != nil; c = c.next {
		if c.untrusted.Load() || now.Sub(c.opened) >= minAge {
			return c
		}
		if ip.untrusted == 0 {
			return nil // the rest are younger still, and nobody untrusted used them
		}
	}
	return nil
}

// busiestLocked returns the connection to reset when the total is reached: the oldest
// evictable one from the IP with the most unvouched connections among the IPs that
// have an evictable one (between IPs with as many, the one whose candidate is older).
// It returns nil if no connection may be reset.
func (l *limitListener) busiestLocked(now time.Time) *limitedConn {
	var victim *limitedConn
	most := 0
	for _, ip := range l.byIP {
		if ip.n < most {
			continue
		}
		c := ip.evictable(now, l.evictAge)
		if c == nil {
			continue
		}
		if ip.n > most || c.opened.Before(victim.opened) {
			victim, most = c, ip.n
		}
	}
	return victim
}

// addLocked counts a new connection, appending it to its key's list.
func (l *limitListener) addLocked(c *limitedConn, now time.Time) {
	c.opened = now
	l.open++
	ip := l.byIP[c.key]
	if ip == nil {
		ip = &ipConns{}
		l.byIP[c.key] = ip
	}
	c.prev = ip.tail
	if ip.tail != nil {
		ip.tail.next = c
	} else {
		ip.head = c
	}
	ip.tail = c
	ip.n++
}

// unlinkLocked removes an unvouched connection from its key's list.
func (l *limitListener) unlinkLocked(c *limitedConn) {
	ip := l.byIP[c.key]
	if ip == nil {
		return
	}
	if c.prev != nil {
		c.prev.next = c.next
	} else {
		ip.head = c.next
	}
	if c.next != nil {
		c.next.prev = c.prev
	} else {
		ip.tail = c.prev
	}
	c.prev, c.next = nil, nil
	ip.n--
	if c.untrusted.Load() {
		ip.untrusted--
	}
	if ip.n == 0 {
		delete(l.byIP, c.key)
	}
}

// releaseLocked stops counting a connection that is closing (once).
func (l *limitListener) releaseLocked(c *limitedConn) {
	if c.closed {
		return
	}
	c.closed = true
	l.open--
	if !c.vouched.Load() {
		l.unlinkLocked(c)
	}
}

// counts returns how many unvouched connections from key count toward its limit, and
// how many connections are open in all.
func (l *limitListener) counts(key string) (fromKey, all int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if ip := l.byIP[key]; ip != nil {
		fromKey = ip.n
	}
	return fromKey, l.open
}

// logLimit notes, at most once per connLogInterval, that a connection met a limit,
// with the limit in effect (256 for a recently trusted IP).
func (l *limitListener) logLimit(ev limitEvent) {
	now := time.Now().UnixNano()
	last := l.lastLog.Load()
	if last != 0 && now-last < int64(connLogInterval) || !l.lastLog.CompareAndSwap(last, now) {
		return
	}
	switch {
	case ev.perIP && ev.refused:
		l.logf("peer: too many connections from %s (at most %d at a time); closing its new ones at once", ev.key, ev.limit)
	case ev.perIP:
		l.logf("peer: too many connections from %s (at most %d at a time); closing its oldest ones that no trusted device uses to make room", ev.key, ev.limit)
	case ev.refused:
		l.logf("peer: too many connections (at most %d at a time); closing new ones at once", ev.limit)
	default:
		l.logf("peer: too many connections (at most %d at a time); closing the oldest ones that no trusted device uses from the addresses with the most (now %s) to make room", ev.limit, ev.evicted)
	}
}

// reset closes a connection that is over a limit or makes room for another one. It is
// reset rather than closed gracefully, so this side keeps no TIME_WAIT state for it
// either.
func reset(c net.Conn) {
	if tc, ok := c.(interface{ SetLinger(sec int) error }); ok {
		_ = tc.SetLinger(0)
	}
	_ = c.Close()
}

// limitedConn is a connection handed out by limitListener; its first Close (or its
// reset to make room for another connection) frees its place.
type limitedConn struct {
	net.Conn
	l      *limitListener
	key    string
	opened time.Time // set under l.mu before the connection is handed out

	vouched   atomic.Bool // a trusted device identified itself (set under l.mu)
	untrusted atomic.Bool // a device that isn't trusted made a request (set under l.mu)

	// guarded by l.mu
	closed     bool
	prev, next *limitedConn // in l.byIP[key] while unvouched and open
}

// vouch stops counting the connection toward its IP's limit, and protects it from
// being reset to make room, because a trusted device has identified itself on it. It
// still counts toward the total.
func (c *limitedConn) vouch() {
	c.l.mu.Lock()
	defer c.l.mu.Unlock()
	if c.closed || c.vouched.Load() {
		return
	}
	c.l.unlinkLocked(c)
	c.vouched.Store(true)
	c.l.trustKeyLocked(c.key)
}

// markUntrusted notes that a device that isn't trusted has made a request on the
// connection: it cannot turn out to be a trusted device's new connection, so it may be
// reset to make room at any age.
func (c *limitedConn) markUntrusted() {
	if c.untrusted.Load() {
		return
	}
	c.l.mu.Lock()
	defer c.l.mu.Unlock()
	if c.closed || c.vouched.Load() || c.untrusted.Load() {
		return
	}
	c.untrusted.Store(true)
	if ip := c.l.byIP[c.key]; ip != nil {
		ip.untrusted++
	}
}

// trustKeyLocked remembers that a trusted device identified itself on key, which
// raises key's limit to perIPTrusted for trustedIPTTL. Caller holds l.mu.
func (l *limitListener) trustKeyLocked(key string) {
	now := l.now()
	if _, ok := l.trusted[key]; !ok && len(l.trusted) >= maxTrustedIPs {
		for k, until := range l.trusted {
			if !now.Before(until) {
				delete(l.trusted, k)
			}
		}
		if len(l.trusted) >= maxTrustedIPs {
			return
		}
	}
	l.trusted[key] = now.Add(trustedIPTTL)
}

// Close implements net.Conn.
func (c *limitedConn) Close() error {
	err := c.Conn.Close()
	c.l.mu.Lock()
	c.l.releaseLocked(c)
	c.l.mu.Unlock()
	return err
}
