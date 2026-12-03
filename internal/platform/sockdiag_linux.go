//go:build linux

package platform

import (
	"encoding/binary"
	"net/netip"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// diagTimeout bounds each netlink send and receive (the kernel answers an exact lookup
// while the request is being sent, so this is only a safety net).
const diagTimeout = time.Second

// diagResult is the outcome of an exact NETLINK_SOCK_DIAG lookup.
type diagResult int

const (
	diagFailed   diagResult = iota // netlink unusable here, or an unexpected answer
	diagNotFound                   // the kernel has no such socket (ENOENT)
	diagFound
)

// diagSeq numbers the requests.
var diagSeq atomic.Uint32

// diagFind looks up the TCP socket whose local address is local and whose remote
// address is remote.
func diagFind(local, remote netip.AddrPort) (sockEntry, diagResult) {
	return diagLookup(local, remote, func(s sockEntry) bool {
		return s.local == local && s.remote == remote
	})
}

// diagLookup sends the exact lookups of diagQueries(local, remote) over one netlink
// socket until the kernel answers with a socket that match accepts. An answer that
// match rejects (with no connection on a 4-tuple, the kernel answers with the listening
// socket the 4-tuple's packets would go to) counts like "no such socket".
func diagLookup(local, remote netip.AddrPort, match func(sockEntry) bool) (sockEntry, diagResult) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_SOCK_DIAG)
	if err != nil {
		return sockEntry{}, diagFailed
	}
	defer unix.Close(fd)
	tv := unix.NsecToTimeval(diagTimeout.Nanoseconds())
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
		return sockEntry{}, diagFailed
	}
	_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_SNDTIMEO, &tv)
	buf := make([]byte, diagMaxReply)
	for _, q := range diagQueries(local, remote) {
		a, err := diagExchange(fd, q, buf)
		switch {
		case err != nil:
			return sockEntry{}, diagFailed
		case a.found && match(a.sock):
			return a.sock, diagFound
		case a.found, a.errno == int(unix.ENOENT):
			// Not this socket: try the next form of the request.
		default:
			return sockEntry{}, diagFailed
		}
	}
	return sockEntry{}, diagNotFound
}

// diagExchange sends q and returns the kernel's answer to it.
func diagExchange(fd int, q diagQuery, buf []byte) (diagAnswer, error) {
	seq := diagSeq.Add(1)
	req := sockDiagRequest(q, seq, binary.NativeEndian)
	for {
		err := unix.Sendto(fd, req, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK})
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return diagAnswer{}, err
		}
		break
	}
	for range 16 {
		n, from, err := unix.Recvfrom(fd, buf, 0)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return diagAnswer{}, err
		}
		if nl, ok := from.(*unix.SockaddrNetlink); !ok || nl.Pid != 0 {
			continue // only the kernel answers
		}
		a, complete, err := parseSockDiagReply(buf[:n], seq, binary.NativeEndian)
		if err != nil {
			return diagAnswer{}, err
		}
		if complete {
			return a, nil
		}
	}
	return diagAnswer{}, errDiagMalformed
}
