package platform

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// LoopbackPeerUID returns the user ID that owns the other end of a TCP connection whose
// local end has a loopback address: local and remote are the conn.LocalAddr() and
// conn.RemoteAddr() of one end. ok is false when the owner can't be determined
// (unsupported OS, a local address that is not loopback, or the other end is gone);
// only Linux supports it (docs/SPEC.md §4). Callers treat ok == false as "unknown", not
// as "another user".
//
// It is symmetric: on a server's accepted connection it returns the client's owner, and
// on a client's connection to a loopback server it returns the owner of the server's
// accepted socket (for a connection the server has not accepted yet: the owner of the
// listening socket that will accept it, which is the same user).
//
// Only the local end must be loopback: a local client may connect to 127.0.0.1 from a
// socket bound to one of the machine's other addresses (a LAN address, docker0), and its
// socket is looked up all the same.
//
// Linux: the other end is the socket whose local address is remote and whose remote
// address is local (an IPv4 address also matches its IPv4-mapped IPv6 form, for
// dual-stack sockets), and its owner is the user that created (or accepted) it. It is
// found with an exact NETLINK_SOCK_DIAG (inet_diag) lookup of that 4-tuple, a constant-
// time hash lookup in the kernel; only where netlink is unavailable (or fails) are
// /proc/net/tcp and /proc/net/tcp6 scanned (concurrent lookups share one scan). An
// answer that names another user is looked up once more (confirmOwner). Sockets no
// process holds any more (TIME_WAIT, orphaned after close) are ignored, so a closed
// connection yields ok == false.
func LoopbackPeerUID(local, remote net.Addr) (uid int, ok bool) {
	defer func() {
		if recover() != nil {
			uid, ok = 0, false
		}
	}()
	return loopbackPeerUID(local, remote)
}

// LoopbackPeerUIDWorks reports whether LoopbackPeerUID can identify the owners of this
// process's own loopback connections on this system: a one-time self-test (cached for
// the life of the process) that opens a connection on 127.0.0.1 and looks up both of its
// ends. Callers use it to decide whether "unknown owner" may be treated as suspicious.
// Always false outside Linux.
func LoopbackPeerUIDWorks() (ok bool) {
	defer recoverValue(&ok, false)
	return peerUIDWorks()
}

// peerUIDWorks runs the self-test of LoopbackPeerUIDWorks once.
var peerUIDWorks = sync.OnceValue(func() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	return peerUIDSelfTest(LoopbackPeerUID)
})

// peerUIDSelfTest connects to a listener on 127.0.0.1 and reports whether lookup
// identifies this process's user as the owner of both ends.
func peerUIDSelfTest(lookup func(local, remote net.Addr) (int, bool)) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return false
	}
	defer ln.Close()
	c, err := net.DialTimeout("tcp4", ln.Addr().String(), 2*time.Second)
	if err != nil {
		return false
	}
	defer c.Close()
	if tl, ok := ln.(*net.TCPListener); ok {
		_ = tl.SetDeadline(time.Now().Add(2 * time.Second))
	}
	s, err := ln.Accept()
	if err != nil {
		return false
	}
	defer s.Close()
	me := os.Getuid()
	client, ok1 := lookup(s.LocalAddr(), s.RemoteAddr()) // the server's view
	server, ok2 := lookup(c.LocalAddr(), c.RemoteAddr()) // the client's view
	return ok1 && ok2 && client == me && server == me
}

// ownerOf returns the user that holds s. A socket a process holds belongs to the user
// that created (or accepted) it. A connection its server has not accepted yet (nobody
// holds it, state ESTABLISHED or SYN_RECV) belongs to the user whose listening socket
// will accept it: listener finds that socket (bound to s.local or to the wildcard
// address on its port). Sockets nobody holds any more (TIME_WAIT, closed, orphaned)
// have no owner.
func ownerOf(s sockEntry, listener func(addr netip.AddrPort) (sockEntry, bool)) (int, bool) {
	if s.inode != 0 {
		return s.uid, true
	}
	switch s.state {
	case tcpEstablished, tcpSynRecv, tcpNewSynRecv:
		if l, ok := listener(s.local); ok && l.inode != 0 {
			return l.uid, true
		}
	}
	return 0, false
}

// confirmOwner returns lookup's answer, but asks a second time when the first names
// another user than me. The kernel reads a socket's owner and its inode one after the
// other (for NETLINK_SOCK_DIAG and /proc/net/tcp alike), and a socket that no process
// holds yet has uid 0 and no inode: a server's end accepted between the two reads comes
// back with its inode and uid 0, as if root held it. By the second lookup the accept
// has finished, while a socket that really is another user's still is. An unknown
// second answer keeps the first one (a socket that has just gone away doesn't become
// ours).
func confirmOwner(me int, lookup func() (int, bool)) (int, bool) {
	uid, ok := lookup()
	if ok && uid != me {
		if again, known := lookup(); known {
			uid = again
		}
	}
	return uid, ok
}

// listenerRank reports how well the listening socket e matches connections to addr, the
// way the kernel prefers listeners: 3 bound to addr itself, 2 bound to the wildcard
// address of addr's family, 1 a dual-stack IPv6 wildcard socket for an IPv4 addr (in
// /proc it can't be told from an IPv6-only one, hence last); 0 no match.
func listenerRank(e sockEntry, addr netip.AddrPort) int {
	if e.state != tcpListen || e.inode == 0 || e.local.Port() != addr.Port() {
		return 0
	}
	a := e.local.Addr()
	switch {
	case a == addr.Addr():
		return 3
	case a.IsUnspecified() && a.Is4() == addr.Addr().Is4():
		return 2
	case a.IsUnspecified() && a.Is6() && addr.Addr().Is4():
		return 1
	}
	return 0
}

// bestListener returns the entry of entries that accepts connections to addr.
func bestListener(entries []sockEntry, addr netip.AddrPort) (sockEntry, bool) {
	var best sockEntry
	rank := 0
	for _, e := range entries {
		if r := listenerRank(e, addr); r > rank {
			best, rank = e, r
		}
	}
	return best, rank > 0
}

// findSocket returns the entry of entries whose local address is local and whose
// remote address is remote, preferring one a process holds (a TIME_WAIT leftover of an
// earlier connection may share the 4-tuple).
func findSocket(entries []sockEntry, local, remote netip.AddrPort) (sockEntry, bool) {
	var found sockEntry
	ok := false
	for _, e := range entries {
		if e.local == local && e.remote == remote {
			if e.inode != 0 {
				return e, true
			}
			if !ok {
				found, ok = e, true
			}
		}
	}
	return found, ok
}

// ---------------------------------------------------------------------------------
// /proc/net/tcp parsing. Pure functions (no build tag) so that every OS tests them;
// only peeruid_linux.go reads the real files.

// parseProcNetTCPLine parses one line of /proc/net/tcp or /proc/net/tcp6, e.g.
//
//	"   3: 0100007F:B98A 0100007F:BAA3 01 00000000:00000000 00:00000000 00000000  1000        0 52541 1 …"
//
// order is the byte order of the kernel that produced the line (binary.NativeEndian
// for the running one): the kernel prints each 32-bit word of an address as a number
// in host byte order. ok is false for the header line and for malformed lines.
func parseProcNetTCPLine(line string, order binary.ByteOrder) (e sockEntry, ok bool) {
	f := strings.Fields(line)
	// sl local_address rem_address st tx_queue:rx_queue tr:tm->when retrnsmt uid timeout inode …
	if len(f) < 10 || len(f[0]) < 2 || !strings.HasSuffix(f[0], ":") {
		return e, false
	}
	if _, err := strconv.ParseUint(strings.TrimSuffix(f[0], ":"), 10, 32); err != nil {
		return e, false
	}
	if strings.IndexByte(f[1], ':') != strings.IndexByte(f[2], ':') {
		return e, false // an IPv4 and an IPv6 column on one line
	}
	local, ok := parseProcNetAddr(f[1], order)
	if !ok {
		return e, false
	}
	remote, ok := parseProcNetAddr(f[2], order)
	if !ok || len(f[3]) != 2 {
		return e, false
	}
	state, err := strconv.ParseUint(f[3], 16, 8)
	if err != nil {
		return e, false
	}
	uid, err := strconv.ParseUint(f[7], 10, 32)
	if err != nil {
		return e, false
	}
	inode, err := strconv.ParseUint(f[9], 10, 64)
	if err != nil {
		return e, false
	}
	return sockEntry{local: local, remote: remote, state: uint8(state), uid: int(uid), inode: inode}, true
}

// parseProcNetAddr parses an address column such as "0100007F:1F90" (IPv4: one 32-bit
// word) or "00000000000000000000000001000000:1F90" (IPv6: four words), the port in
// hexadecimal. IPv4-mapped IPv6 addresses are returned as IPv4.
func parseProcNetAddr(s string, order binary.ByteOrder) (netip.AddrPort, bool) {
	hexAddr, hexPort, ok := strings.Cut(s, ":")
	if !ok || len(hexPort) != 4 || (len(hexAddr) != 8 && len(hexAddr) != 32) {
		return netip.AddrPort{}, false
	}
	port, err := strconv.ParseUint(hexPort, 16, 16)
	if err != nil {
		return netip.AddrPort{}, false
	}
	var b [16]byte
	for i := 0; i < len(hexAddr)/8; i++ {
		w, err := strconv.ParseUint(hexAddr[8*i:8*i+8], 16, 32)
		if err != nil {
			return netip.AddrPort{}, false
		}
		order.PutUint32(b[4*i:], uint32(w))
	}
	var addr netip.Addr
	if len(hexAddr) == 8 {
		addr = netip.AddrFrom4([4]byte(b[:4]))
	} else {
		addr = netip.AddrFrom16(b).Unmap()
	}
	return netip.AddrPortFrom(addr, uint16(port)), true
}

// procLocalPort returns the local port of a /proc/net/tcp[6] line without parsing the
// rest (ok is false when the line has no such column), so that a scan parses only the
// lines it wants.
func procLocalPort(line string) (uint16, bool) {
	f := strings.TrimLeft(line, " ")
	sp := strings.IndexByte(f, ' ')
	if sp < 0 {
		return 0, false
	}
	f = strings.TrimLeft(f[sp:], " ") // the local address column
	if sp = strings.IndexByte(f, ' '); sp >= 0 {
		f = f[:sp]
	}
	colon := strings.IndexByte(f, ':')
	if colon < 0 || len(f)-colon != 5 {
		return 0, false
	}
	port, err := strconv.ParseUint(f[colon+1:], 16, 16)
	return uint16(port), err == nil
}

// scanProcNetTCP returns the entries of a /proc/net/tcp or /proc/net/tcp6 listing whose
// local port is in ports.
func scanProcNetTCP(r io.Reader, ports map[uint16]bool, order binary.ByteOrder) []sockEntry {
	var out []sockEntry
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 512), 64<<10)
	for sc.Scan() {
		line := sc.Text()
		if p, ok := procLocalPort(line); !ok || !ports[p] {
			continue
		}
		if e, ok := parseProcNetTCPLine(line, order); ok {
			out = append(out, e)
		}
	}
	return out
}

// tcpAddrPort converts a TCP net.Addr into an unmapped netip.AddrPort (ok is false for
// other address types and invalid addresses).
func tcpAddrPort(a net.Addr) (netip.AddrPort, bool) {
	var ap netip.AddrPort
	switch t := a.(type) {
	case *net.TCPAddr:
		if t == nil {
			return ap, false
		}
		ap = t.AddrPort()
	default:
		if a == nil || !strings.HasPrefix(a.Network(), "tcp") {
			return ap, false
		}
		p, err := netip.ParseAddrPort(a.String())
		if err != nil {
			return ap, false
		}
		ap = p
	}
	addr := ap.Addr().Unmap().WithZone("")
	if !addr.IsValid() || ap.Port() == 0 {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(addr, ap.Port()), true
}

// loopbackPair validates the local and remote addresses of one end of a TCP connection
// whose local address is a loopback address, and returns them unmapped. The remote
// address may be any unicast address of the same family: a local program can connect
// to 127.0.0.1 from a socket bound to one of the machine's other addresses.
func loopbackPair(local, remote net.Addr) (l, r netip.AddrPort, ok bool) {
	l, ok1 := tcpAddrPort(local)
	r, ok2 := tcpAddrPort(remote)
	if !ok1 || !ok2 || !l.Addr().IsLoopback() || l.Addr().Is4() != r.Addr().Is4() ||
		r.Addr().IsUnspecified() || r.Addr().IsMulticast() {
		return netip.AddrPort{}, netip.AddrPort{}, false
	}
	return l, r, true
}
