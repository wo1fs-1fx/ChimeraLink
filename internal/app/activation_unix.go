//go:build linux || darwin

package app

import (
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
)

// closeOnExec marks a passed descriptor close-on-exec, as sd_listen_fds(3) does, so it
// doesn't leak into the programs that the core starts.
func closeOnExec(fd int) { syscall.CloseOnExec(fd) }

// uiListenerFromFD turns the passed descriptor fd into the UI listener
// (checkUIListener). The descriptor itself is closed (the listener holds a duplicate),
// also when it is refused: only systemd's copy keeps the socket then. A descriptor that
// is not a socket is left alone: it is not what systemd passes for chimeralink.socket, so
// the environment was wrong and it may be a file of this process.
func uiListenerFromFD(fd int) (net.Listener, error) {
	sotype, err := syscall.GetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_TYPE)
	if err != nil {
		return nil, fmt.Errorf("descriptor %d is not a socket (%v): %w", fd, err, errNotUISocket)
	}
	// Only an IPv4 or IPv6 stream socket goes to net.FileListener (anything else, a
	// Unix socket for example, is refused here without it).
	sa, err := syscall.Getsockname(fd)
	inet := false
	switch sa.(type) {
	case *syscall.SockaddrInet4, *syscall.SockaddrInet6:
		inet = err == nil
	}
	if !inet || sotype != syscall.SOCK_STREAM {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("descriptor %d is not a TCP socket: %w", fd, errNotUISocket)
	}
	f := os.NewFile(uintptr(fd), uiSocketName)
	defer f.Close()
	ln, err := net.FileListener(f)
	if err != nil {
		return nil, fmt.Errorf("descriptor %d: %v: %w", fd, err, errNotUISocket)
	}
	if err := checkUIListener(ln); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}

// isListening reports whether listen(2) was called on ln's socket (SO_ACCEPTCONN): a
// connected socket, which systemd passes with Accept=yes, isn't a listener. Where
// SO_ACCEPTCONN can't be read (macOS), a socket without a peer counts as listening.
func isListening(ln *net.TCPListener) bool {
	rc, err := ln.SyscallConn()
	if err != nil {
		return false
	}
	listening := false
	if err := rc.Control(func(fd uintptr) {
		v, err := syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_ACCEPTCONN)
		switch {
		case err == nil:
			listening = v != 0
		case errors.Is(err, syscall.ENOPROTOOPT):
			_, perr := syscall.Getpeername(int(fd))
			listening = perr != nil
		}
	}); err != nil {
		return false
	}
	return listening
}
