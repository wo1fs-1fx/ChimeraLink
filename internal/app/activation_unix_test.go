//go:build linux || darwin

package app

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Socket activation inside the test process: the descriptors that systemd would pass from 3
// are laid out at free high descriptors instead (firstListenFD points there), and
// LISTEN_PID names this process. TestSocketActivationChildCore (Linux) does the real
// thing: a child process started with descriptors from 3, like chimeralink.service.

// fdInfo reports whether fd is open, whether it is close-on-exec and its inode.
func fdInfo(fd int) (open, cloexec bool, ino uint64) {
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	if err != nil {
		return false, false, 0
	}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) == nil {
		ino = uint64(st.Ino)
	}
	return true, flags&unix.FD_CLOEXEC != 0, ino
}

// inodeOf returns the inode of a file, socket or listener (its socket's).
func inodeOf(t *testing.T, x any) uint64 {
	t.Helper()
	sc, ok := x.(syscall.Conn)
	if !ok {
		t.Fatalf("%T has no descriptor", x)
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var ino uint64
	if err := rc.Control(func(fd uintptr) { _, _, ino = fdInfo(int(fd)) }); err != nil {
		t.Fatal(err)
	}
	return ino
}

// passFDs lays copies of the descriptors of xs (files, sockets, listeners) out at
// consecutive free descriptors, without close-on-exec as systemd passes them, and
// points firstListenFD at the first one. Descriptors that still hold those copies are
// closed when the test ends.
func passFDs(t *testing.T, xs ...syscall.Conn) []int {
	t.Helper()
	start := 0
	for cand := 600; cand < 6000 && start == 0; cand += 100 {
		start = cand
		for i := range xs {
			if open, _, _ := fdInfo(cand + i); open {
				start = 0
				break
			}
		}
	}
	if start == 0 {
		t.Fatal("no free descriptors")
	}
	fds := make([]int, len(xs))
	for i, x := range xs {
		fd, ino := start+i, inodeOf(t, x)
		rc, err := x.SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		var derr error
		if err := rc.Control(func(src uintptr) { derr = unix.Dup2(int(src), fd) }); err != nil || derr != nil {
			t.Fatalf("dup2: %v %v", err, derr)
		}
		fds[i] = fd
		t.Cleanup(func() {
			if open, _, got := fdInfo(fd); open && got == ino {
				_ = unix.Close(fd)
			}
		})
	}
	old := firstListenFD
	firstListenFD = start
	t.Cleanup(func() { firstListenFD = old })
	return fds
}

// setListenEnv sets LISTEN_PID, LISTEN_FDS and LISTEN_FDNAMES for one test (names "-":
// unset); the test's end restores them.
func setListenEnv(t *testing.T, pid, n int, names string) {
	t.Helper()
	t.Setenv("LISTEN_PID", strconv.Itoa(pid))
	t.Setenv("LISTEN_FDS", strconv.Itoa(n))
	t.Setenv("LISTEN_FDNAMES", names)
	if names == "-" {
		_ = os.Unsetenv("LISTEN_FDNAMES")
	}
}

// checkListenEnvGone fails if any LISTEN_* variable is still set (processes that the
// core starts get its environment).
func checkListenEnvGone(t *testing.T) {
	t.Helper()
	for _, k := range listenEnv {
		if v, ok := os.LookupEnv(k); ok {
			t.Errorf("%s=%q is still in the environment", k, v)
		}
	}
}

// quitByAPI asks e's core to quit (POST /api/local/quit) and waits until it has shut
// down.
func (e *testEnv) quitByAPI() {
	e.t.Helper()
	e.call("POST", "/api/local/quit", nil, 200, nil)
	select {
	case <-e.a.Done():
	case <-time.After(5 * time.Second):
		e.t.Fatal("the core didn't quit")
	}
	_ = e.a.Close()
}

// stillAccepts checks that ln (systemd's copy of the socket) accepts a new connection.
func stillAccepts(t *testing.T, ln net.Listener) {
	t.Helper()
	c, err := net.DialTimeout("tcp", ln.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatalf("connecting to %s after the core stopped: %v", ln.Addr(), err)
	}
	defer c.Close()
	_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(3 * time.Second))
	s, err := ln.Accept()
	if err != nil {
		t.Fatalf("systemd's copy of the socket doesn't accept any more: %v", err)
	}
	s.Close()
}

// The service's start: the socket named chimeralink-ui (here the second of two passed
// sockets) becomes the UI listener and its port the UI port, which is logged when it
// isn't the configured one. The LISTEN_* variables are gone and no passed descriptor
// is left to programs the core starts. A quit on request stops chimeralink.socket first;
// systemd's copy of the socket keeps accepting after the core has gone.
func TestInheritedUIListener(t *testing.T) {
	systemd, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer systemd.Close()
	other, err := net.Listen("tcp4", "127.0.0.1:0") // another socket of the service
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	fds := passFDs(t, other.(*net.TCPListener), systemd.(*net.TCPListener))
	setListenEnv(t, os.Getpid(), 2, "metrics:chimeralink-ui")
	port := systemd.Addr().(*net.TCPAddr).Port
	configured := freePort(t)
	e := newTestEnv(t, ModeHeadless, func(o *Options, _ *fakeSys) { o.UIPort = configured })

	if !e.a.uiInherited || e.a.uiPort != port {
		t.Fatalf("UI port %d (inherited %v), want systemd's %d\n%s", e.a.uiPort, e.a.uiInherited, port, e.logText())
	}
	checkListenEnvGone(t)
	if open, _, _ := fdInfo(fds[1]); open {
		t.Errorf("the passed UI descriptor %d is still open (the listener has a duplicate)", fds[1])
	}
	if open, cloexec, _ := fdInfo(fds[0]); !open || !cloexec {
		t.Errorf("the other passed descriptor: open %v, close-on-exec %v; want open and close-on-exec", open, cloexec)
	}
	// Served on systemd's socket: token rules, launch codes and the proof as usual.
	e.call("GET", "/api/local/ping", nil, 200, nil)
	var env Env
	e.call("GET", "/api/local/state", nil, 200, &struct {
		Env *Env `json:"env"`
	}{&env})
	if env.UIPort != port {
		t.Errorf("env.ui_port %d, want %d", env.UIPort, port)
	}
	if status, body, _ := e.redeemCode(e.a.launch.issue()); status != 200 || !strings.Contains(body, e.a.token) {
		t.Errorf("redeem = %d %s", status, body)
	}
	info, err := ReadRuntime(e.dir)
	if err != nil || info.UIPort != port {
		t.Errorf("runtime.json: %+v %v", info, err)
	}
	log := e.logText()
	// --ui-port (here Options.UIPort) never moves the socket: chimeralink install takes
	// its port from config.json's ui_port, which is what the log says to set.
	moveHint := `(to move the socket, set "ui_port": ` + strconv.Itoa(configured) + " in " +
		filepath.Join(e.dir, "config.json") + ", then run chimeralink install)"
	if !strings.Contains(log, "UI port "+strconv.Itoa(port)+" (socket of systemd's chimeralink.socket)") ||
		strings.Count(log, "holds port "+strconv.Itoa(port)+", so ChimeraLink uses it instead of port "+strconv.Itoa(configured)+" "+moveHint) != 1 {
		t.Errorf("log:\n%s", log)
	}

	e.quitByAPI()
	e.sys.mu.Lock()
	stops := e.sys.socketStops
	e.sys.mu.Unlock()
	if stops != 1 || !strings.Contains(e.logText(), "stopped chimeralink.socket") {
		t.Errorf("chimeralink.socket stopped %d times on a requested quit, want 1:\n%s", stops, e.logText())
	}
	stillAccepts(t, systemd)
}

// Without names (an older systemd, systemd-socket-activate) the first passed
// descriptor is the UI socket. A stop that nobody asked for (a signal, `systemctl
// --user restart`) keeps chimeralink.socket, and so does a failing stop (logged).
func TestInheritedUIListenerWithoutNames(t *testing.T) {
	systemd, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer systemd.Close()
	passFDs(t, systemd.(*net.TCPListener))
	setListenEnv(t, os.Getpid(), 1, "-")
	e := newTestEnv(t, ModeHeadless) // UIPort: any, so nothing to log about the port
	if !e.a.uiInherited || e.a.uiPort != systemd.Addr().(*net.TCPAddr).Port {
		t.Fatalf("UI port %d (inherited %v)", e.a.uiPort, e.a.uiInherited)
	}
	checkListenEnvGone(t)
	e.call("GET", "/api/local/ping", nil, 200, nil)
	_ = e.a.Close() // stopped, not asked to quit
	e.sys.mu.Lock()
	stops := e.sys.socketStops
	e.sys.mu.Unlock()
	if stops != 0 || strings.Contains(e.logText(), "holds port") {
		t.Errorf("stops %d:\n%s", stops, e.logText())
	}
	stillAccepts(t, systemd)

	// A failing stop is logged; the quit goes on.
	systemd2, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer systemd2.Close()
	passFDs(t, systemd2.(*net.TCPListener))
	setListenEnv(t, os.Getpid(), 1, "chimeralink-ui")
	e2 := newTestEnv(t, ModeHeadless, func(_ *Options, s *fakeSys) { s.socketStopErr = errors.New("systemctl failed") })
	if !e2.a.uiInherited {
		t.Fatal("not inherited")
	}
	e2.a.quitOnRequest() // the tray's Quit
	_ = e2.a.Close()
	if !strings.Contains(e2.logText(), "couldn't stop chimeralink.socket: systemctl failed; a connection to port "+strconv.Itoa(e2.a.uiPort)) {
		t.Errorf("log:\n%s", e2.logText())
	}
	stillAccepts(t, systemd2)

	// A stop that hangs doesn't hold the quit up for long.
	old := stopUISocketWait
	stopUISocketWait = 100 * time.Millisecond
	t.Cleanup(func() { stopUISocketWait = old })
	systemd3, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer systemd3.Close()
	passFDs(t, systemd3.(*net.TCPListener))
	setListenEnv(t, os.Getpid(), 1, "chimeralink-ui")
	hang := make(chan struct{})
	defer close(hang)
	e3 := newTestEnv(t, ModeHeadless, func(_ *Options, s *fakeSys) { s.socketStopped = hang })
	start := time.Now()
	e3.quitByAPI()
	if d := time.Since(start); d > 3*time.Second || !strings.Contains(e3.logText(), "chimeralink.socket didn't stop within 100ms; quitting anyway") {
		t.Errorf("quit took %v:\n%s", d, e3.logText())
	}
}

// A passed socket that isn't a listening TCP socket on 127.0.0.1 is refused and closed
// (only systemd's copy remains); the core binds a port of its own as before, and a quit
// doesn't touch chimeralink.socket. A passed descriptor that isn't a socket at all is left
// open (it may not be one systemd passed) but close-on-exec.
func TestPassedUISocketRefused(t *testing.T) {
	type passed struct {
		x      syscall.Conn
		socket bool // a socket (closed when refused), not some other file
	}
	cases := map[string]func(t *testing.T) passed{
		"tcp on all addresses": func(t *testing.T) passed {
			ln, err := net.Listen("tcp4", "0.0.0.0:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { ln.Close() })
			return passed{ln.(*net.TCPListener), true}
		},
		"tcp on ::1": func(t *testing.T) passed {
			ln, err := net.Listen("tcp6", "[::1]:0")
			if err != nil {
				t.Skipf("no IPv6 loopback: %v", err)
			}
			t.Cleanup(func() { ln.Close() })
			return passed{ln.(*net.TCPListener), true}
		},
		"tcp on 127.0.0.2": func(t *testing.T) passed {
			ln, err := net.Listen("tcp4", "127.0.0.2:0")
			if err != nil {
				t.Skipf("127.0.0.2 isn't usable here: %v", err)
			}
			t.Cleanup(func() { ln.Close() })
			return passed{ln.(*net.TCPListener), true}
		},
		"connected tcp": func(t *testing.T) passed {
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { ln.Close() })
			c, err := net.Dial("tcp4", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { c.Close() })
			return passed{c.(*net.TCPConn), true}
		},
		"udp": func(t *testing.T) passed {
			c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { c.Close() })
			return passed{c, true}
		},
		"unix": func(t *testing.T) passed {
			ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(t.TempDir(), "s"), Net: "unix"})
			if err != nil {
				fds, perr := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0) // the path may be too long
				if perr != nil {
					t.Fatal(err, perr)
				}
				f0, f1 := os.NewFile(uintptr(fds[0]), "a"), os.NewFile(uintptr(fds[1]), "b")
				t.Cleanup(func() { f0.Close(); f1.Close() })
				return passed{f0, true}
			}
			t.Cleanup(func() { ln.Close() })
			return passed{ln, true}
		},
		"regular file": func(t *testing.T) passed {
			f, err := os.CreateTemp(t.TempDir(), "notasocket")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { f.Close() })
			return passed{f, false}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			p := setup(t)
			fd := passFDs(t, p.x)[0]
			ino := inodeOf(t, p.x)
			setListenEnv(t, os.Getpid(), 1, "chimeralink-ui")
			e := newTestEnv(t, ModeHeadless)
			if e.a.uiInherited || e.a.uiPort == 0 {
				t.Fatalf("UI port %d, inherited %v", e.a.uiPort, e.a.uiInherited)
			}
			if c, ok := p.x.(interface{ LocalAddr() net.Addr }); ok && strings.HasSuffix(c.LocalAddr().String(), ":"+strconv.Itoa(e.a.uiPort)) {
				t.Errorf("the UI port %d is the passed socket's (%s)", e.a.uiPort, c.LocalAddr())
			}
			if l, ok := p.x.(net.Listener); ok && strings.HasSuffix(l.Addr().String(), ":"+strconv.Itoa(e.a.uiPort)) {
				t.Errorf("the UI port %d is the passed socket's (%s)", e.a.uiPort, l.Addr())
			}
			checkListenEnvGone(t)
			open, cloexec, got := fdInfo(fd)
			switch {
			case p.socket && open && got == ino:
				t.Errorf("the refused socket is still open at %d", fd)
			case !p.socket && (!open || !cloexec || got != ino):
				t.Errorf("the passed non-socket: open %v, close-on-exec %v; want it left open, close-on-exec", open, cloexec)
			}
			if !strings.Contains(e.logText(), "not using the socket that systemd passed") {
				t.Errorf("log:\n%s", e.logText())
			}
			e.call("GET", "/api/local/ping", nil, 200, nil)
			e.quitByAPI()
			e.sys.mu.Lock()
			stops := e.sys.socketStops
			e.sys.mu.Unlock()
			if stops != 0 {
				t.Errorf("chimeralink.socket stopped %d times by a core that doesn't use it", stops)
			}
		})
	}
}

// Descriptors passed to another process (LISTEN_PID isn't ours), or none named
// chimeralink-ui, are not used; the variables go either way.
func TestPassedSocketsNotForTheUI(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pid      int
		names    string
		touched  bool // marked close-on-exec
		logEntry string
	}{
		{"another process", os.Getpid() + 1, "chimeralink-ui", false, ""},
		{"no chimeralink-ui", os.Getpid(), "metrics", true, "systemd passed 1 socket(s) but none named chimeralink-ui"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			systemd, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer systemd.Close()
			fd := passFDs(t, systemd.(*net.TCPListener))[0]
			setListenEnv(t, tc.pid, 1, tc.names)
			e := newTestEnv(t, ModeHeadless)
			if e.a.uiInherited || e.a.uiPort == systemd.Addr().(*net.TCPAddr).Port {
				t.Fatalf("UI port %d, inherited %v", e.a.uiPort, e.a.uiInherited)
			}
			checkListenEnvGone(t)
			if open, cloexec, _ := fdInfo(fd); !open || cloexec != tc.touched {
				t.Errorf("descriptor %d: open %v, close-on-exec %v", fd, open, cloexec)
			}
			if !strings.Contains(e.logText(), tc.logEntry) {
				t.Errorf("log:\n%s", e.logText())
			}
			e.call("GET", "/api/local/ping", nil, 200, nil)
		})
	}
}
