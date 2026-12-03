package discovery

import (
	"container/list"
	"net/netip"
	"time"
)

// tsMemory remembers, for tsMemoryFor, the newest timestamp of devices that left
// the peer table (expired, said bye, were evicted or removed), so a replay of
// one of their older datagrams cannot bring them back (protocol.Announcement).
// It holds at most maxRemembered devices; the least recently remembered one
// makes room for a new one. Not safe for concurrent use (guarded by Service.mu).
type tsMemory struct {
	byID  map[string]*list.Element // of *rememberedTS
	order list.List                // front: most recently remembered
}

// rememberedTS is one entry of a tsMemory.
type rememberedTS struct {
	id string
	ts int64
	at time.Time // when it was (last) remembered
}

// remember records ts as the newest timestamp of device id (keeping a newer one
// already remembered) and makes it the most recently remembered entry.
func (m *tsMemory) remember(id string, ts int64, now time.Time) {
	if ts <= 0 {
		return
	}
	if m.byID == nil {
		m.byID = make(map[string]*list.Element)
	}
	if e := m.byID[id]; e != nil {
		r := e.Value.(*rememberedTS)
		if now.Sub(r.at) >= tsMemoryFor {
			r.ts = 0 // aged out: start over
		}
		r.ts, r.at = max(r.ts, ts), now
		m.order.MoveToFront(e)
		return
	}
	for len(m.byID) >= maxRemembered {
		m.removeElement(m.order.Back())
	}
	m.byID[id] = m.order.PushFront(&rememberedTS{id: id, ts: ts, at: now})
}

// lookup returns the timestamp remembered for id within tsMemoryFor (0 if none).
func (m *tsMemory) lookup(id string, now time.Time) int64 {
	e := m.byID[id]
	if e == nil {
		return 0
	}
	r := e.Value.(*rememberedTS)
	if now.Sub(r.at) >= tsMemoryFor {
		return 0
	}
	return r.ts
}

// forget drops what is remembered for id (a newer datagram of it was accepted).
func (m *tsMemory) forget(id string) {
	if e := m.byID[id]; e != nil {
		m.removeElement(e)
	}
}

// expire drops the entries remembered tsMemoryFor ago or earlier.
func (m *tsMemory) expire(now time.Time) {
	for e := m.order.Back(); e != nil; {
		prev := e.Prev()
		if now.Sub(e.Value.(*rememberedTS).at) >= tsMemoryFor {
			m.removeElement(e)
		}
		e = prev
	}
}

// len returns the number of remembered devices.
func (m *tsMemory) len() int { return len(m.byID) }

// reset forgets everything.
func (m *tsMemory) reset() {
	clear(m.byID)
	m.order.Init()
}

func (m *tsMemory) removeElement(e *list.Element) {
	delete(m.byID, e.Value.(*rememberedTS).id)
	m.order.Remove(e)
}

// sourceLimiter limits how many new devices (peer table entries) UDP datagrams
// from one source IP may introduce: at most newIDsPerSource within any
// newIDWindow (only devices the table doesn't remember count, see
// Service.chargedLocked). It tracks at most maxSources IPs. Not safe for
// concurrent use (guarded by Service.mu).
type sourceLimiter struct {
	recent map[netip.Addr][]time.Time // introduction times within newIDWindow, oldest first
}

// window returns ip's introductions within newIDWindow before now.
func (l *sourceLimiter) window(ip netip.Addr, now time.Time) []time.Time {
	ts := l.recent[ip]
	i := 0
	for i < len(ts) && now.Sub(ts[i]) >= newIDWindow {
		i++
	}
	return ts[i:]
}

// available reports whether ip may introduce another new device now.
func (l *sourceLimiter) available(ip netip.Addr, now time.Time) bool {
	return len(l.window(ip, now)) < newIDsPerSource
}

// allow records a new device introduced by ip if it may introduce one, and
// reports whether it may.
func (l *sourceLimiter) allow(ip netip.Addr, now time.Time) bool {
	ts := l.window(ip, now)
	if len(ts) >= newIDsPerSource {
		return false
	}
	if l.recent == nil {
		l.recent = make(map[netip.Addr][]time.Time)
	}
	if _, known := l.recent[ip]; !known && len(l.recent) >= maxSources {
		l.expire(now)
		for k := range l.recent { // still full: map order is random, drop any one
			if len(l.recent) < maxSources {
				break
			}
			delete(l.recent, k)
		}
	}
	l.recent[ip] = append(ts[:len(ts):len(ts)], now)
	return true
}

// expire forgets the IPs without an introduction within newIDWindow.
func (l *sourceLimiter) expire(now time.Time) {
	for ip := range l.recent {
		if ts := l.window(ip, now); len(ts) == 0 {
			delete(l.recent, ip)
		} else {
			l.recent[ip] = ts
		}
	}
}

// reset forgets everything.
func (l *sourceLimiter) reset() { clear(l.recent) }
