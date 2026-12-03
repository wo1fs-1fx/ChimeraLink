package app

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
)

// systemd socket activation of the window and command-line port (docs/SPEC.md §8.1).
// The Linux background service, chimeralink.service, starts with the listening
// socket of chimeralink.socket (ListenStream=127.0.0.1:<ui port>,
// FileDescriptorName=chimeralink-ui). systemd keeps that socket open while the core is down
// (after a crash, during `systemctl --user restart`, while an update restarts the
// service), so no other program, another user's included, can take ChimeraLink's window
// address in the meantime: connections wait in the socket's backlog until the core is
// back. The descriptors come with the protocol of sd_listen_fds(3).
const (
	// listenFDsStart is SD_LISTEN_FDS_START, the first passed descriptor.
	listenFDsStart = 3
	// uiSocketName is chimeralink.socket's FileDescriptorName.
	uiSocketName = "chimeralink-ui"
	// maxListenFDs bounds LISTEN_FDS: more is a broken environment, not systemd.
	maxListenFDs = 1024
)

// listenEnv lists the environment variables of the protocol: LISTEN_PID, LISTEN_FDS,
// LISTEN_FDNAMES.
var listenEnv = [...]string{"LISTEN_PID", "LISTEN_FDS", "LISTEN_FDNAMES"}

// firstListenFD is the descriptor that LISTEN_FDS counts from (listenFDsStart; tests
// move it to descriptors they can set up inside the test process).
var firstListenFD = listenFDsStart

// passedUIFD interprets LISTEN_PID, LISTEN_FDS and LISTEN_FDNAMES (pid is this
// process's): n is the number of descriptors passed to this process (0 when none were,
// or when they were meant for another process), and fd the one that holds the UI
// socket: the one named chimeralink-ui, or the first one when no names were passed. ok is
// false when none of them is the UI socket.
func passedUIFD(listenPID, listenFDs, listenFDNames string, pid int) (fd, n int, ok bool) {
	if p, err := strconv.Atoi(listenPID); err != nil || p != pid {
		return 0, 0, false
	}
	n, err := strconv.Atoi(listenFDs)
	if err != nil || n < 1 || n > maxListenFDs {
		return 0, 0, false
	}
	if listenFDNames == "" {
		return firstListenFD, n, true
	}
	for i, name := range strings.Split(listenFDNames, ":") {
		if i >= n {
			break
		}
		if name == uiSocketName {
			return firstListenFD + i, n, true
		}
	}
	return 0, n, false
}

// inheritUIListener returns the UI listener that systemd passed to this process, or nil
// when there is none or it can't be used: it must be a listening TCP socket on
// 127.0.0.1 (the address every window, launch URL and the command line use); another
// socket is closed (uiListenerFromFD), and the core binds a port of its own as usual.
// The LISTEN_* variables are removed from the environment either way, and the passed
// descriptors are marked close-on-exec, so programs that the core starts (browsers,
// xdg-open, helpers) never take them for their own.
func (a *App) inheritUIListener() net.Listener {
	var vals [len(listenEnv)]string
	for i, k := range listenEnv {
		vals[i] = os.Getenv(k)
		_ = os.Unsetenv(k)
	}
	fd, n, ok := passedUIFD(vals[0], vals[1], vals[2], os.Getpid())
	if n == 0 {
		return nil
	}
	for i := range n {
		closeOnExec(firstListenFD + i)
	}
	if !ok {
		a.logf("local UI: systemd passed %d socket(s) but none named %s; listening on a port of its own", n, uiSocketName)
		return nil
	}
	ln, err := uiListenerFromFD(fd)
	if err != nil {
		a.logf("local UI: not using the socket that systemd passed: %v; listening on a port of its own", err)
		return nil
	}
	return ln
}

// errNotUISocket explains why a passed socket is not used.
var errNotUISocket = errors.New("only a listening TCP socket on 127.0.0.1 can be ChimeraLink's window port")

// checkUIListener reports whether ln, made from a passed descriptor, may serve the UI:
// a TCP socket on 127.0.0.1 (or its IPv4-mapped form) that listens. Another address,
// 0.0.0.0, ::1 and 127.0.0.2 included, would not be where windows and the command line
// connect to (or would answer the network).
func checkUIListener(ln net.Listener) error {
	tl, ok := ln.(*net.TCPListener)
	if !ok {
		return fmt.Errorf("it is a %s socket (%s): %w", ln.Addr().Network(), ln.Addr(), errNotUISocket)
	}
	addr, _ := tl.Addr().(*net.TCPAddr)
	if addr == nil || !addr.IP.Equal(net.IPv4(127, 0, 0, 1)) || addr.Port == 0 {
		return fmt.Errorf("it is bound to %s: %w", tl.Addr(), errNotUISocket)
	}
	if !isListening(tl) {
		return fmt.Errorf("it is not listening: %w", errNotUISocket)
	}
	return nil
}
