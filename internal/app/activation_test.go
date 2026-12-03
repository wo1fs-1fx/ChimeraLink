package app

import (
	"strconv"
	"testing"
)

// Socket activation: which passed descriptor is the UI socket (sd_listen_fds(3) protocol).
func TestPassedUIFD(t *testing.T) {
	const pid = 4242
	for _, tc := range []struct {
		pid, fds, names string
		fd, n           int
		ok              bool
	}{
		{"4242", "1", "", 3, 1, true},                                // no names: the first one
		{"4242", "1", "chimeralink-ui", 3, 1, true},                  // chimeralink.socket
		{"4242", "3", "a:b:chimeralink-ui", 5, 3, true},              // a service with more sockets
		{"4242", "2", "chimeralink-ui:chimeralink-ui", 3, 2, true},   // the first of two
		{"4242", "2", "metrics:web", 0, 2, false},                    // passed, but none is ours
		{"4242", "1", "a:chimeralink-ui", 0, 1, false},               // a name beyond LISTEN_FDS doesn't count
		{"4242", "2", "chimeralink-uix:CHIMERALINK-UI", 0, 2, false}, // exact names only
		{"4243", "1", "chimeralink-ui", 0, 0, false},                 // meant for another process
		{"", "1", "chimeralink-ui", 0, 0, false},
		{" 4242", "1", "", 0, 0, false},
		{"4242", "0", "", 0, 0, false},
		{"4242", "-1", "", 0, 0, false},
		{"4242", "x", "", 0, 0, false},
		{"4242", "", "", 0, 0, false},
		{"4242", strconv.Itoa(maxListenFDs + 1), "", 0, 0, false},
		{"4242", strconv.Itoa(maxListenFDs), "", 3, maxListenFDs, true},
	} {
		fd, n, ok := passedUIFD(tc.pid, tc.fds, tc.names, pid)
		if fd != tc.fd || n != tc.n || ok != tc.ok {
			t.Errorf("LISTEN_PID=%q LISTEN_FDS=%q LISTEN_FDNAMES=%q: fd %d, n %d, %v; want %d, %d, %v",
				tc.pid, tc.fds, tc.names, fd, n, ok, tc.fd, tc.n, tc.ok)
		}
	}
}
