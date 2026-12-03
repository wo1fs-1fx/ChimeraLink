//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package discovery

import (
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

// reuseControl sets SO_REUSEADDR and SO_REUSEPORT before bind so several ChimeraLink
// instances (or a restarted one) can share the discovery port; all of them then
// receive multicast and broadcast announcements. Failures are ignored: the bind
// then fails if the port is taken and Start falls back to an ephemeral port.
func reuseControl(_, _ string, c syscall.RawConn) error {
	return c.Control(func(fd uintptr) {
		_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
		_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
	})
}

// isAddrInUse reports an "already joined" multicast membership error.
func isAddrInUse(err error) bool { return errors.Is(err, unix.EADDRINUSE) }
