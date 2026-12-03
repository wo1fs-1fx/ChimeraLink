//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd || windows)

package discovery

import (
	"strings"
	"syscall"
)

// reuseControl is a no-op on platforms without the socket options we use.
func reuseControl(_, _ string, _ syscall.RawConn) error { return nil }

// isAddrInUse reports an "already joined" multicast membership error.
func isAddrInUse(err error) bool {
	return err != nil && strings.Contains(err.Error(), "address already in use")
}
