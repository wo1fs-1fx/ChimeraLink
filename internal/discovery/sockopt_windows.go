package discovery

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// reuseControl sets SO_REUSEADDR before bind so several ChimeraLink instances can share
// the discovery port (Windows has no SO_REUSEPORT; SO_REUSEADDR has those
// semantics for UDP). Failures are ignored: the bind then fails if the port is
// taken and Start falls back to an ephemeral port. Go already disables
// SIO_UDP_CONNRESET/NETRESET on UDP sockets, so ICMP errors do not break reads.
func reuseControl(_, _ string, c syscall.RawConn) error {
	return c.Control(func(fd uintptr) {
		_ = windows.SetsockoptInt(windows.Handle(fd), windows.SOL_SOCKET, windows.SO_REUSEADDR, 1)
	})
}

// isAddrInUse reports an "already joined" multicast membership error.
func isAddrInUse(err error) bool { return errors.Is(err, windows.WSAEADDRINUSE) }
