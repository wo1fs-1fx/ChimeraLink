//go:build linux

package platform

import (
	"encoding/binary"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
)

// The kernel's TCP socket tables for this process's network namespace (variables so
// tests can point them at fixtures).
var (
	procNetTCP  = "/proc/net/tcp"
	procNetTCP6 = "/proc/net/tcp6"
)

// diagEnabled lets tests turn the NETLINK_SOCK_DIAG lookup off (the /proc fallback is
// then used, as on a system without netlink).
var diagEnabled = true

// diagWorks reports (once per process) whether exact NETLINK_SOCK_DIAG lookups work
// here: the kernel answers "no such socket" with the same ENOENT when the inet_diag
// modules are missing, so only a lookup that finds a known socket proves it.
var diagWorks = sync.OnceValue(func() bool {
	return peerUIDSelfTest(func(local, remote net.Addr) (int, bool) {
		l, r, ok := loopbackPair(local, remote)
		if !ok {
			return 0, false
		}
		s, res := diagFind(r, l)
		if res != diagFound || s.inode == 0 {
			return 0, false
		}
		return s.uid, true
	})
})

// loopbackPeerUID looks up the other end of a connection whose local end is a loopback
// address: the socket whose local address is the remote address and vice versa.
func loopbackPeerUID(local, remote net.Addr) (int, bool) {
	l, r, ok := loopbackPair(local, remote)
	if !ok {
		return 0, false
	}
	return socketOwner(r, l)
}

// socketOwner returns the owner (ownerOf) of the TCP socket whose local address is local
// and whose remote address is remote, looked up a second time when it is another user
// (confirmOwner: a server's end that was being accepted can come back as root's).
func socketOwner(local, remote netip.AddrPort) (int, bool) {
	return confirmOwner(os.Getuid(), func() (int, bool) { return socketOwnerOnce(local, remote) })
}

// socketOwnerOnce looks the socket of socketOwner up once: with NETLINK_SOCK_DIAG when
// it works, else in /proc/net/tcp[6].
func socketOwnerOnce(local, remote netip.AddrPort) (int, bool) {
	if diagEnabled && diagWorks() {
		s, res := diagFind(local, remote)
		switch res {
		case diagFound:
			return ownerOf(s, diagListener)
		case diagNotFound:
			return 0, false
		}
		// diagFailed (a transient error): read the tables instead.
	}
	entries := procEntries(local.Port())
	s, ok := findSocket(entries, local, remote)
	if !ok {
		return 0, false
	}
	return ownerOf(s, func(addr netip.AddrPort) (sockEntry, bool) {
		// The listener shares the connection's local port, so the same scan has it.
		return bestListener(entries, addr)
	})
}

// diagListener finds the listening socket that accepts connections to addr with
// NETLINK_SOCK_DIAG: an exact lookup of a socket whose remote address is unspecified
// finds no connection, and the kernel then answers with the listener its incoming
// connections would go to (bound to addr or to the wildcard address).
func diagListener(addr netip.AddrPort) (sockEntry, bool) {
	unspecified := netip.IPv6Unspecified()
	if addr.Addr().Is4() {
		unspecified = netip.IPv4Unspecified()
	}
	s, res := diagLookup(addr, netip.AddrPortFrom(unspecified, 0), func(s sockEntry) bool {
		return listenerRank(s, addr) > 0
	})
	return s, res == diagFound
}

// ---------------------------------------------------------------------------------
// The /proc fallback. Concurrent lookups share scans: a lookup joins the next scan (one
// that starts after it arrived, so it sees the socket) and one scan answers all of them,
// so a flood of connections costs one scan at a time instead of one each.

// procBatch is one scan of the tables: the local ports its lookups want, and (when done
// is closed) the matching entries.
type procBatch struct {
	ports   map[uint16]bool
	entries []sockEntry
	done    chan struct{}
}

// procScanner runs the scans in a goroutine of its own while lookups wait.
var procScanner struct {
	mu      sync.Mutex
	next    *procBatch // collects lookups until the running scan ends
	running bool
}

// procScans counts table scans (tests).
var procScans atomic.Int64

// procEntries returns every entry of /proc/net/tcp and /proc/net/tcp6, read after this
// call began, whose local port is port.
func procEntries(port uint16) []sockEntry {
	s := &procScanner
	s.mu.Lock()
	if s.next == nil {
		s.next = &procBatch{ports: make(map[uint16]bool), done: make(chan struct{})}
	}
	b := s.next
	b.ports[port] = true
	if !s.running {
		s.running = true
		go runProcScans()
	}
	s.mu.Unlock()
	<-b.done
	var out []sockEntry
	for _, e := range b.entries {
		if e.local.Port() == port {
			out = append(out, e)
		}
	}
	return out
}

// runProcScans scans for the waiting batches until none is left.
func runProcScans() {
	s := &procScanner
	for {
		s.mu.Lock()
		b := s.next
		s.next = nil
		if b == nil {
			s.running = false
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		scanProcBatch(b)
	}
}

// scanProcBatch reads both tables for b and wakes its lookups.
func scanProcBatch(b *procBatch) {
	defer close(b.done)
	defer func() {
		if recover() != nil {
			b.entries = nil
		}
	}()
	procScans.Add(1)
	for _, name := range []string{procNetTCP, procNetTCP6} {
		f, err := os.Open(name)
		if err != nil {
			continue
		}
		b.entries = append(b.entries, scanProcNetTCP(f, b.ports, binary.NativeEndian)...)
		f.Close()
	}
}
