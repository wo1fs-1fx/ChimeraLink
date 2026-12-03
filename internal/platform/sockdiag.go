package platform

import (
	"encoding/binary"
	"errors"
	"net/netip"
)

// NETLINK_SOCK_DIAG messages (linux/netlink.h, linux/sock_diag.h, linux/inet_diag.h)
// for LoopbackPeerUID: an exact inet_diag lookup of one TCP socket by its 4-tuple, which
// the kernel answers from its socket hash tables in constant time, unlike a scan of
// /proc/net/tcp. These are pure functions (no build tag) so that every OS tests them;
// sockdiag_linux.go talks to the kernel.
//
// A request is a struct nlmsghdr followed by a struct inet_diag_req_v2; the answer is a
// struct nlmsghdr followed by a struct inet_diag_msg (plus attributes we do not ask
// for), or an NLMSG_ERROR message carrying a negative errno (ENOENT: no such socket).
// Header fields and the socket's uid and inode are in host byte order (order); ports
// and addresses are in network byte order.

const (
	nlmsgHdrLen      = 16  // sizeof(struct nlmsghdr)
	nlmsgError       = 2   // NLMSG_ERROR
	nlmsgDone        = 3   // NLMSG_DONE
	nlmFRequest      = 0x1 // NLM_F_REQUEST
	sockDiagByFamily = 20  // SOCK_DIAG_BY_FAMILY
	inetDiagReqV2Len = 56  // sizeof(struct inet_diag_req_v2)
	inetDiagMsgLen   = 72  // sizeof(struct inet_diag_msg)
	diagAFInet       = 2   // AF_INET
	diagAFInet6      = 10  // AF_INET6 (Linux)
	diagProtoTCP     = 6   // IPPROTO_TCP
	diagNoCookie     = ^uint32(0)
	diagLoopbackIf   = 1 // LOOPBACK_IFINDEX: lo is interface 1 in every network namespace
	diagMaxReply     = 32 << 10
)

// TCP states as the kernel reports them (include/net/tcp_states.h).
const (
	tcpEstablished = 0x01
	tcpSynRecv     = 0x03
	tcpTimeWait    = 0x06
	tcpListen      = 0x0A
	tcpNewSynRecv  = 0x0C
)

// errDiagMalformed reports a reply that is not a well-formed netlink message.
var errDiagMalformed = errors.New("malformed sock_diag reply")

// sockEntry is one TCP socket of this network namespace, as NETLINK_SOCK_DIAG or
// /proc/net/tcp[6] describe it.
type sockEntry struct {
	local, remote netip.AddrPort // IPv4-mapped IPv6 addresses are unmapped
	state         uint8          // TCP state (tcpEstablished, tcpListen, …)
	uid           int            // the user that created (or accepted) the socket
	inode         uint64         // 0: no process holds the socket (TIME_WAIT, orphaned, not accepted yet)
}

// diagQuery is one exact lookup: the socket whose local address is local and whose
// remote address is remote, asked as family (diagAFInet or diagAFInet6, which sends
// IPv4 addresses IPv4-mapped) on interface ifindex.
type diagQuery struct {
	family        uint8
	local, remote netip.AddrPort
	ifindex       uint32
}

// diagQueries returns the exact lookups that find the socket local→remote (both
// unmapped), in order: by its own family first, then (IPv4) as IPv4-mapped IPv6
// addresses, each on interface 0 and then on the loopback interface. The kernel only
// matches a socket bound to a device (SO_BINDTODEVICE, which needs no privilege for an
// unbound socket) when the request names that device; a socket that reaches a loopback
// address is bound to nothing or to lo.
func diagQueries(local, remote netip.AddrPort) []diagQuery {
	families := []uint8{diagAFInet6}
	if local.Addr().Is4() {
		families = []uint8{diagAFInet, diagAFInet6}
	}
	var qs []diagQuery
	for _, f := range families {
		for _, ifindex := range []uint32{0, diagLoopbackIf} {
			qs = append(qs, diagQuery{family: f, local: local, remote: remote, ifindex: ifindex})
		}
	}
	return qs
}

// sockDiagRequest encodes q as a netlink request with sequence number seq.
func sockDiagRequest(q diagQuery, seq uint32, order binary.ByteOrder) []byte {
	b := make([]byte, nlmsgHdrLen+inetDiagReqV2Len)
	order.PutUint32(b[0:], uint32(len(b))) // nlmsg_len
	order.PutUint16(b[4:], sockDiagByFamily)
	order.PutUint16(b[6:], nlmFRequest) // an exact lookup: no NLM_F_DUMP
	order.PutUint32(b[8:], seq)
	order.PutUint32(b[12:], 0) // nlmsg_pid
	r := b[nlmsgHdrLen:]
	r[0] = q.family // sdiag_family
	r[1] = diagProtoTCP
	order.PutUint32(r[4:], ^uint32(0)) // idiag_states: any (exact lookups ignore it)
	id := r[8:]                        // struct inet_diag_sockid
	binary.BigEndian.PutUint16(id[0:], q.local.Port())
	binary.BigEndian.PutUint16(id[2:], q.remote.Port())
	putDiagAddr(id[4:20], q.family, q.local.Addr())
	putDiagAddr(id[20:36], q.family, q.remote.Addr())
	order.PutUint32(id[36:], q.ifindex)
	order.PutUint32(id[40:], diagNoCookie) // INET_DIAG_NOCOOKIE: any socket with this 4-tuple
	order.PutUint32(id[44:], diagNoCookie)
	return b
}

// putDiagAddr writes a into the 16-byte address field dst as family sends it.
func putDiagAddr(dst []byte, family uint8, a netip.Addr) {
	if family == diagAFInet {
		v4 := a.As4()
		copy(dst, v4[:])
		return
	}
	v6 := a.As16() // IPv4 addresses become IPv4-mapped
	copy(dst, v6[:])
}

// diagAnswer is the kernel's answer to one request.
type diagAnswer struct {
	found bool      // a socket message arrived
	sock  sockEntry // the socket (when found)
	errno int       // the error of an NLMSG_ERROR answer (positive), else 0
}

// parseSockDiagReply looks through the netlink messages in b for the answer to request
// seq: a SOCK_DIAG_BY_FAMILY message or an NLMSG_ERROR. complete is false when b holds
// no answer to seq (keep reading).
func parseSockDiagReply(b []byte, seq uint32, order binary.ByteOrder) (a diagAnswer, complete bool, err error) {
	for len(b) > 0 {
		if len(b) < nlmsgHdrLen {
			return diagAnswer{}, false, errDiagMalformed
		}
		n := order.Uint32(b[0:])
		if n < nlmsgHdrLen || uint64(n) > uint64(len(b)) {
			return diagAnswer{}, false, errDiagMalformed
		}
		typ, mseq := order.Uint16(b[4:]), order.Uint32(b[8:])
		payload := b[nlmsgHdrLen:n]
		if next := (uint64(n) + 3) &^ 3; next < uint64(len(b)) { // NLMSG_ALIGN
			b = b[next:]
		} else {
			b = nil
		}
		if mseq != seq {
			continue // not ours
		}
		switch typ {
		case nlmsgError:
			if len(payload) < 4 {
				return diagAnswer{}, false, errDiagMalformed
			}
			e := int32(order.Uint32(payload))
			if e == 0 {
				continue // an acknowledgement (not asked for)
			}
			if e > 0 {
				return diagAnswer{}, false, errDiagMalformed
			}
			return diagAnswer{errno: int(-int64(e))}, true, nil
		case nlmsgDone:
			return diagAnswer{}, true, nil
		case sockDiagByFamily:
			s, ok := parseInetDiagMsg(payload, order)
			if !ok {
				return diagAnswer{}, false, errDiagMalformed
			}
			return diagAnswer{found: true, sock: s}, true, nil
		}
	}
	return diagAnswer{}, false, nil
}

// parseInetDiagMsg decodes a struct inet_diag_msg (attributes after it are ignored).
func parseInetDiagMsg(p []byte, order binary.ByteOrder) (sockEntry, bool) {
	if len(p) < inetDiagMsgLen {
		return sockEntry{}, false
	}
	family, state := p[0], p[1]
	id := p[4:52]
	local, ok1 := diagAddrPort(family, id[4:20], binary.BigEndian.Uint16(id[0:]))
	remote, ok2 := diagAddrPort(family, id[20:36], binary.BigEndian.Uint16(id[2:]))
	if !ok1 || !ok2 {
		return sockEntry{}, false
	}
	return sockEntry{
		local:  local,
		remote: remote,
		state:  state,
		uid:    int(order.Uint32(p[64:])),
		inode:  uint64(order.Uint32(p[68:])),
	}, true
}

// diagAddrPort decodes a 16-byte address field of family (IPv4-mapped addresses are
// unmapped).
func diagAddrPort(family uint8, b []byte, port uint16) (netip.AddrPort, bool) {
	switch family {
	case diagAFInet:
		return netip.AddrPortFrom(netip.AddrFrom4([4]byte(b[:4])), port), true
	case diagAFInet6:
		return netip.AddrPortFrom(netip.AddrFrom16([16]byte(b[:16])).Unmap(), port), true
	}
	return netip.AddrPort{}, false
}
