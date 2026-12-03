//go:build linux

package platform

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// LoopbackPeerUID against real sockets of this kernel (run in Docker as a normal user
// and as root; as root helper processes running as nobody make or accept the
// connections). Most tests run twice (forEachMethod): with the NETLINK_SOCK_DIAG lookup
// and with the /proc/net/tcp fallback alone.

// nobody is the user the helper processes run as.
const nobody = 65534

// forEachMethod runs f with the NETLINK_SOCK_DIAG lookup (no /proc scan may happen) and
// with the /proc fallback alone (as on a system without netlink).
func forEachMethod(t *testing.T, f func(t *testing.T)) {
	t.Helper()
	t.Run("netlink", func(t *testing.T) {
		if !diagWorks() {
			t.Fatal("NETLINK_SOCK_DIAG lookups don't work here")
		}
		before := procScans.Load()
		f(t)
		if n := procScans.Load() - before; n != 0 {
			t.Errorf("%d scans of /proc/net/tcp although netlink works", n)
		}
	})
	t.Run("proc", func(t *testing.T) {
		withoutNetlink(t)
		before := procScans.Load()
		f(t)
		if procScans.Load() == before && !t.Skipped() {
			t.Error("the /proc tables were not read")
		}
	})
}

// withoutNetlink makes lookups use the /proc tables until the test ends.
func withoutNetlink(t *testing.T) {
	old := diagEnabled
	diagEnabled = false
	t.Cleanup(func() { diagEnabled = old })
}

// acceptOne accepts one connection on ln within ten seconds and closes it when the test
// ends.
func acceptOne(t *testing.T, ln net.Listener) net.Conn {
	t.Helper()
	if tl, ok := ln.(*net.TCPListener); ok {
		_ = tl.SetDeadline(time.Now().Add(10 * time.Second))
	}
	c, err := ln.Accept()
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// listenLoopback listens on addr ("tcp4"/"tcp6") and closes the listener when the test
// ends.
func listenLoopback(t *testing.T, network, addr string) net.Listener {
	t.Helper()
	ln, err := net.Listen(network, addr)
	if err != nil {
		if network == "tcp6" {
			t.Skipf("no IPv6 loopback: %v", err)
		}
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}

// tableEntries returns every entry of the socket table file whose local address is
// local and whose remote address is remote, whatever its state.
func tableEntries(t *testing.T, file string, local, remote netip.AddrPort) []sockEntry {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var out []sockEntry
	for _, line := range strings.Split(string(data), "\n") {
		if e, ok := parseProcNetTCPLine(line, binary.NativeEndian); ok && e.local == local && e.remote == remote {
			out = append(out, e)
		}
	}
	return out
}

// checkOwner fails unless LoopbackPeerUID(local, remote) is want (ok).
func checkOwner(t *testing.T, what string, local, remote net.Addr, want int) {
	t.Helper()
	if uid, ok := LoopbackPeerUID(local, remote); !ok || uid != want {
		t.Fatalf("%s: LoopbackPeerUID(%v, %v) = %d, %v; want %d", what, local, remote, uid, ok, want)
	}
}

// nonLoopbackIPv4 returns one of this machine's IPv4 addresses that is not loopback
// (Docker: the container's eth0), or skips the test.
func nonLoopbackIPv4(t *testing.T) net.IP {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Skipf("no interface addresses: %v", err)
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
			return n.IP.To4()
		}
	}
	t.Skip("no non-loopback IPv4 address (run Docker without --network none)")
	return nil
}

func TestLoopbackPeerUIDOwnConnection(t *testing.T) {
	forEachMethod(t, func(t *testing.T) {
		for _, tt := range []struct{ name, network, addr string }{
			{"IPv4", "tcp4", "127.0.0.1:0"},
			{"IPv6", "tcp6", "[::1]:0"},
		} {
			t.Run(tt.name, func(t *testing.T) {
				ln := listenLoopback(t, tt.network, tt.addr)
				c, err := net.Dial(tt.network, ln.Addr().String())
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				s := acceptOne(t, ln)
				checkOwner(t, "server side", s.LocalAddr(), s.RemoteAddr(), os.Getuid())
				// Symmetric: the client learns who accepted its connection.
				checkOwner(t, "client side", c.LocalAddr(), c.RemoteAddr(), os.Getuid())
			})
		}
	})
}

// TestLoopbackPeerUIDNonLoopbackClient: a local client may connect to
// 127.0.0.1 from a socket bound to one of the machine's other addresses; the server
// must still learn who it is.
func TestLoopbackPeerUIDNonLoopbackClient(t *testing.T) {
	ip := nonLoopbackIPv4(t)
	forEachMethod(t, func(t *testing.T) {
		ln := listenLoopback(t, "tcp4", "127.0.0.1:0")
		d := net.Dialer{LocalAddr: &net.TCPAddr{IP: ip}, Timeout: 5 * time.Second}
		c, err := d.Dial("tcp4", ln.Addr().String())
		if err != nil {
			t.Skipf("connect from %v to %v: %v", ip, ln.Addr(), err)
		}
		defer c.Close()
		s := acceptOne(t, ln)
		if got := s.RemoteAddr().(*net.TCPAddr).IP; !got.Equal(ip) {
			t.Fatalf("the server sees %v, want %v", got, ip)
		}
		checkOwner(t, "client bound to "+ip.String(), s.LocalAddr(), s.RemoteAddr(), os.Getuid())

		// The same from a dual-stack socket bound to ::ffff:<ip>.
		fd := dualStackSocket(t)
		defer syscall.Close(fd)
		src := &syscall.SockaddrInet6{}
		copy(src.Addr[:], ip.To16())
		if err := syscall.Bind(fd, src); err != nil {
			t.Fatalf("bind ::ffff:%v: %v", ip, err)
		}
		if err := syscall.Connect(fd, mappedLoopback(ln.Addr().(*net.TCPAddr).Port)); err != nil {
			t.Fatalf("connect to ::ffff:127.0.0.1: %v", err)
		}
		s2 := acceptOne(t, ln)
		checkOwner(t, "dual-stack client bound to ::ffff:"+ip.String(), s2.LocalAddr(), s2.RemoteAddr(), os.Getuid())
	})
}

// mappedLoopback is ::ffff:127.0.0.1 as a socket address with port.
func mappedLoopback(port int) *syscall.SockaddrInet6 {
	sa := &syscall.SockaddrInet6{Port: port}
	copy(sa.Addr[:], net.IPv4(127, 0, 0, 1).To16())
	return sa
}

// dualStackSocket returns a new IPv6 TCP socket that also handles IPv4 (IPV6_V6ONLY 0).
func dualStackSocket(t *testing.T) int {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET6, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Skipf("no IPv6 sockets: %v", err)
	}
	if err := syscall.SetsockoptInt(fd, syscall.IPPROTO_IPV6, syscall.IPV6_V6ONLY, 0); err != nil {
		syscall.Close(fd)
		t.Skipf("no dual-stack sockets: %v", err)
	}
	return fd
}

// A dual-stack client (an IPv6 socket connected to ::ffff:127.0.0.1) is listed in
// /proc/net/tcp6 with IPv4-mapped addresses while the server sees plain IPv4 ones.
func TestLoopbackPeerUIDMappedClient(t *testing.T) {
	forEachMethod(t, func(t *testing.T) {
		ln := listenLoopback(t, "tcp4", "127.0.0.1:0")
		fd := dualStackSocket(t)
		defer syscall.Close(fd)
		if err := syscall.Connect(fd, mappedLoopback(ln.Addr().(*net.TCPAddr).Port)); err != nil {
			t.Skipf("connect to ::ffff:127.0.0.1: %v", err)
		}
		s := acceptOne(t, ln)
		checkOwner(t, "dual-stack client", s.LocalAddr(), s.RemoteAddr(), os.Getuid())
		l, r, _ := loopbackPair(s.LocalAddr(), s.RemoteAddr())
		if len(tableEntries(t, procNetTCP, r, l)) != 0 || len(tableEntries(t, procNetTCP6, r, l)) != 1 {
			t.Fatal("the client's socket should be listed in /proc/net/tcp6 only")
		}
	})
}

// A dual-stack server (an IPv6 listener on ::ffff:127.0.0.1) sees IPv4-mapped
// addresses while the IPv4 client is listed in /proc/net/tcp.
func TestLoopbackPeerUIDDualStackServer(t *testing.T) {
	forEachMethod(t, func(t *testing.T) {
		fd := dualStackSocket(t)
		if err := syscall.Bind(fd, mappedLoopback(0)); err != nil {
			syscall.Close(fd)
			t.Skipf("bind ::ffff:127.0.0.1: %v", err)
		}
		if err := syscall.Listen(fd, 8); err != nil {
			syscall.Close(fd)
			t.Fatal(err)
		}
		f := os.NewFile(uintptr(fd), "dual-stack listener")
		ln, err := net.FileListener(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		c, err := net.Dial("tcp4", "127.0.0.1:"+strconv.Itoa(ln.Addr().(*net.TCPAddr).Port))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		s := acceptOne(t, ln)
		if ip := s.RemoteAddr().(*net.TCPAddr).IP; len(ip) != net.IPv6len {
			t.Logf("server-side remote address %v is not in IPv6 form", s.RemoteAddr())
		}
		checkOwner(t, "IPv4 client of a dual-stack server", s.LocalAddr(), s.RemoteAddr(), os.Getuid())
		checkOwner(t, "client of a dual-stack server", c.LocalAddr(), c.RemoteAddr(), os.Getuid())
	})
}

// A connection the server has not accepted yet: its socket is in the kernel's tables,
// but no process holds it. The client learns the owner of the listening socket, so a
// server cannot hide behind a late accept (or TCP_DEFER_ACCEPT).
func TestLoopbackPeerUIDNotAcceptedYet(t *testing.T) {
	forEachMethod(t, func(t *testing.T) {
		for _, deferAccept := range []bool{false, true} {
			ln := listenLoopback(t, "tcp4", "127.0.0.1:0")
			if deferAccept {
				rc, err := ln.(*net.TCPListener).SyscallConn()
				if err != nil {
					t.Fatal(err)
				}
				var serr error
				if err := rc.Control(func(fd uintptr) {
					serr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, unix.TCP_DEFER_ACCEPT, 30)
				}); err != nil || serr != nil {
					t.Fatalf("TCP_DEFER_ACCEPT: %v %v", err, serr)
				}
			}
			c, err := net.Dial("tcp4", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			l, r, _ := loopbackPair(c.LocalAddr(), c.RemoteAddr())
			for _, e := range tableEntries(t, procNetTCP, r, l) {
				t.Logf("defer accept %v: the server's end before accept: %v -> %v state %02X uid %d inode %d", deferAccept, e.local, e.remote, e.state, e.uid, e.inode)
			}
			checkOwner(t, fmt.Sprintf("not accepted yet (defer accept %v)", deferAccept), c.LocalAddr(), c.RemoteAddr(), os.Getuid())
		}
	})
}

// With no connection on a 4-tuple the kernel's exact lookup answers with the listener
// on its local address: that must not count as the other end.
func TestLoopbackPeerUIDNoConnectionToListener(t *testing.T) {
	forEachMethod(t, func(t *testing.T) {
		ln := listenLoopback(t, "tcp4", "127.0.0.1:0")
		other := listenLoopback(t, "tcp4", "127.0.0.1:0")
		// "Our" end would be other's address; the other end would be the socket bound
		// to ln's address and connected to it: only the listener is there.
		if uid, ok := LoopbackPeerUID(other.Addr(), ln.Addr()); ok {
			t.Fatalf("LoopbackPeerUID with no connection = %d, ok; want unknown", uid)
		}
		// The same with a wildcard listener.
		any4 := listenLoopback(t, "tcp4", "0.0.0.0:0")
		port := any4.Addr().(*net.TCPAddr).Port
		if uid, ok := LoopbackPeerUID(other.Addr(), &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}); ok {
			t.Fatalf("LoopbackPeerUID next to a wildcard listener = %d, ok; want unknown", uid)
		}
	})
}

// A client socket bound to the loopback device (SO_BINDTODEVICE, allowed without
// privileges since Linux 5.7) is only found by a lookup on that interface.
func TestLoopbackPeerUIDDeviceBoundClient(t *testing.T) {
	forEachMethod(t, func(t *testing.T) {
		ln := listenLoopback(t, "tcp4", "127.0.0.1:0")
		d := net.Dialer{Timeout: 5 * time.Second, Control: func(_, _ string, rc syscall.RawConn) error {
			var serr error
			if err := rc.Control(func(fd uintptr) { serr = unix.BindToDevice(int(fd), "lo") }); err != nil {
				return err
			}
			return serr
		}}
		c, err := d.Dial("tcp4", ln.Addr().String())
		if err != nil {
			t.Skipf("connect from a socket bound to lo: %v", err)
		}
		defer c.Close()
		s := acceptOne(t, ln)
		checkOwner(t, "client bound to lo", s.LocalAddr(), s.RemoteAddr(), os.Getuid())
	})
}

// Helper processes for the tests that need another user (run as nobody by a test
// running as root). The test binary runs itself with one of these variables set:
const (
	// peerUIDHelperEnv: connect to this address, send our uid and keep the connection
	// open until the server closes it.
	peerUIDHelperEnv = "CHIMERALINK_TEST_PEERUID_CONNECT"
	// peerUIDBindEnv: with peerUIDHelperEnv, connect from this local address.
	peerUIDBindEnv = "CHIMERALINK_TEST_PEERUID_BIND"
	// peerUIDListenEnv: listen on 127.0.0.1, print the address on stdout, accept one
	// connection once a line arrives on stdin, send our uid on it and keep it open
	// until stdin closes.
	peerUIDListenEnv = "CHIMERALINK_TEST_PEERUID_LISTEN"
)

func TestLoopbackPeerUIDHelperProcess(t *testing.T) {
	switch {
	case os.Getenv(peerUIDHelperEnv) != "":
		d := net.Dialer{Timeout: 10 * time.Second}
		if ip := os.Getenv(peerUIDBindEnv); ip != "" {
			d.LocalAddr = &net.TCPAddr{IP: net.ParseIP(ip)}
		}
		c, err := d.Dial("tcp", os.Getenv(peerUIDHelperEnv))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if _, err := io.WriteString(c, strconv.Itoa(os.Getuid())+"\n"); err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(30 * time.Second))
		_, _ = io.Copy(io.Discard, c) // until the server closes the connection
	case os.Getenv(peerUIDListenEnv) != "":
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		fmt.Println(ln.Addr())
		in := bufio.NewReader(os.Stdin)
		if _, err := in.ReadString('\n'); err != nil {
			return
		}
		c, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_, _ = io.WriteString(c, strconv.Itoa(os.Getuid())+"\n")
		_, _ = io.Copy(io.Discard, in) // until stdin closes
	default:
		t.Skip("helper process of the tests that need another user")
	}
}

// startHelper starts the test binary as nobody with the given helper variables and
// returns it with its stdin and stdout (killed when the test ends).
func startHelper(t *testing.T, env ...string) (*exec.Cmd, io.WriteCloser, *bufio.Reader) {
	t.Helper()
	if os.Getuid() != 0 {
		t.Skip("needs root to start a process as another user")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestLoopbackPeerUIDHelperProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(), env...)
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: nobody, Gid: nobody}}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		if errors.Is(err, os.ErrPermission) {
			t.Skipf("nobody cannot run the test binary: %v", err)
		}
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("helper stderr: %s", stderr.String())
		}
	})
	return cmd, stdin, bufio.NewReader(stdout)
}

// TestLoopbackPeerUIDOtherUser: a client running as another user (nobody), connecting
// from 127.0.0.1 and from a non-loopback address of this machine.
func TestLoopbackPeerUIDOtherUser(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root to start a client as another user")
	}
	sources := []string{""}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
				sources = append(sources, n.IP.String())
				break
			}
		}
	}
	if len(sources) == 1 {
		t.Log("no non-loopback IPv4 address: only the 127.0.0.1 client is checked")
	}
	forEachMethod(t, func(t *testing.T) {
		for _, from := range sources {
			ln := listenLoopback(t, "tcp4", "127.0.0.1:0")
			startHelper(t, peerUIDHelperEnv+"="+ln.Addr().String(), peerUIDBindEnv+"="+from)
			s := acceptOne(t, ln)
			_ = s.SetReadDeadline(time.Now().Add(10 * time.Second))
			line, err := bufio.NewReader(s).ReadString('\n')
			if err != nil || strings.TrimSpace(line) != strconv.Itoa(nobody) {
				t.Fatalf("helper said %q, %v", line, err)
			}
			t.Logf("client from %q seen as %v", from, s.RemoteAddr())
			checkOwner(t, "client running as nobody from "+s.RemoteAddr().String(), s.LocalAddr(), s.RemoteAddr(), nobody)
			s.Close()
		}
	})
}

// TestLoopbackPeerUIDOtherUsersListener: the client side learns that another user's
// program (a port squatter) holds the address, before and after it accepts.
func TestLoopbackPeerUIDOtherUsersListener(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root to start a listener as another user")
	}
	forEachMethod(t, func(t *testing.T) {
		_, stdin, stdout := startHelper(t, peerUIDListenEnv+"=1")
		addr, err := stdout.ReadString('\n')
		if err != nil {
			t.Fatalf("helper: %v", err)
		}
		c, err := net.DialTimeout("tcp4", strings.TrimSpace(addr), 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		checkOwner(t, "listener of nobody, not accepted yet", c.LocalAddr(), c.RemoteAddr(), nobody)
		if _, err := io.WriteString(stdin, "accept\n"); err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
		if line, err := bufio.NewReader(c).ReadString('\n'); err != nil || strings.TrimSpace(line) != strconv.Itoa(nobody) {
			t.Fatalf("helper said %q, %v", line, err)
		}
		checkOwner(t, "connection accepted by nobody", c.LocalAddr(), c.RemoteAddr(), nobody)
	})
}

func TestLoopbackPeerUIDUnknown(t *testing.T) {
	forEachMethod(t, func(t *testing.T) {
		ln := listenLoopback(t, "tcp4", "127.0.0.1:0")
		server := ln.Addr()

		// No socket is connected from that port.
		if uid, ok := LoopbackPeerUID(server, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}); ok {
			t.Fatalf("unknown client port: %d, ok", uid)
		}
		// A client address nothing uses.
		if uid, ok := LoopbackPeerUID(server, &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 50000}); ok {
			t.Fatalf("unknown non-loopback client: %d, ok", uid)
		}
		// Not a loopback end: never looked up.
		if uid, ok := LoopbackPeerUID(&net.TCPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 47474}, &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 50000}); ok {
			t.Fatalf("non-loopback server: %d, ok", uid)
		}
		if _, ok := LoopbackPeerUID(nil, nil); ok {
			t.Fatal("nil addresses: ok")
		}

		// A closed connection: the client closes first, so its end lingers in TIME_WAIT,
		// which the kernel lists with uid 0 (root) and inode 0. It must not count as root.
		c, err := net.Dial("tcp4", server.String())
		if err != nil {
			t.Fatal(err)
		}
		s := acceptOne(t, ln)
		local, remote := s.LocalAddr(), s.RemoteAddr()
		checkOwner(t, "open connection", local, remote, os.Getuid())
		c.Close()
		_ = s.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadAll(s); err != nil {
			t.Fatalf("waiting for the client's close: %v", err)
		}
		// The server's end is still open: the client's end is orphaned (FIN_WAIT2).
		if uid, ok := LoopbackPeerUID(local, remote); ok {
			t.Fatalf("client closed: LoopbackPeerUID = %d, ok; want unknown", uid)
		}
		s.Close()
		l, r, _ := loopbackPair(local, remote)
		deadline := time.Now().Add(5 * time.Second)
		for {
			entries := tableEntries(t, procNetTCP, r, l)
			if e := entries; len(e) == 1 && e[0].state == tcpTimeWait {
				t.Logf("the client's end: %v -> %v state %02X uid %d inode %d", e[0].local, e[0].remote, e[0].state, e[0].uid, e[0].inode)
				break
			}
			if time.Now().After(deadline) {
				t.Logf("the client's end did not reach TIME_WAIT: %+v", entries)
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if uid, ok := LoopbackPeerUID(local, remote); ok {
			t.Fatalf("closed connection: LoopbackPeerUID = %d, ok; want unknown", uid)
		}
	})
}

// TestSockDiagLookups checks the netlink lookup on its own.
func TestSockDiagLookups(t *testing.T) {
	ln := listenLoopback(t, "tcp4", "127.0.0.1:0")
	c, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s := acceptOne(t, ln)
	cl, _ := tcpAddrPort(c.LocalAddr())
	sl, _ := tcpAddrPort(s.LocalAddr())
	got, res := diagFind(cl, sl)
	if res != diagFound || got.uid != os.Getuid() || got.inode == 0 || got.state != tcpEstablished || got.local != cl || got.remote != sl {
		t.Fatalf("diagFind(client end) = %+v, %v", got, res)
	}
	// The same socket as /proc lists it.
	if e := tableEntries(t, procNetTCP, cl, sl); len(e) != 1 || e[0].inode != got.inode || e[0].uid != got.uid {
		t.Fatalf("/proc says %+v, netlink %+v", e, got)
	}
	if _, res := diagFind(cl, netip.MustParseAddrPort("127.0.0.1:1")); res != diagNotFound {
		t.Fatalf("diagFind(no such socket) = %v", res)
	}
	l, ok := diagListener(sl)
	if !ok || l.state != tcpListen || l.uid != os.Getuid() || l.local != sl {
		t.Fatalf("diagListener = %+v, %v", l, ok)
	}
	if l, ok := diagListener(netip.MustParseAddrPort("127.0.0.1:1")); ok {
		t.Fatalf("diagListener(no listener) = %+v", l)
	}
	if !diagWorks() {
		t.Fatal("diagWorks = false")
	}
}

func TestLoopbackPeerUIDWorks(t *testing.T) {
	if !LoopbackPeerUIDWorks() {
		t.Fatal("LoopbackPeerUIDWorks = false on Linux")
	}
	start := time.Now()
	for range 100 {
		if !LoopbackPeerUIDWorks() {
			t.Fatal("LoopbackPeerUIDWorks changed")
		}
	}
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("100 calls took %v: the self-test is not cached", d)
	}
	// The self-test fails when the lookup does.
	if peerUIDSelfTest(func(net.Addr, net.Addr) (int, bool) { return 0, false }) {
		t.Fatal("self-test passed with a failing lookup")
	}
	if peerUIDSelfTest(func(net.Addr, net.Addr) (int, bool) { return os.Getuid() + 1, true }) {
		t.Fatal("self-test passed with a wrong owner")
	}
	var seen [][2]string
	if !peerUIDSelfTest(func(l, r net.Addr) (int, bool) {
		seen = append(seen, [2]string{l.String(), r.String()})
		return LoopbackPeerUID(l, r)
	}) || len(seen) != 2 || seen[0][0] != seen[1][1] || seen[0][1] != seen[1][0] {
		t.Fatalf("self-test lookups %q: want both ends of one connection", seen)
	}
}

// TestProcScansShared: concurrent /proc lookups share scans, and each sees sockets that
// existed when it began.
func TestProcScansShared(t *testing.T) {
	withoutNetlink(t)
	ln := listenLoopback(t, "tcp4", "127.0.0.1:0")
	const n = 40
	conns := make([]net.Conn, n)
	for i := range conns {
		c, err := net.Dial("tcp4", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		acceptOne(t, ln)
		conns[i] = c
	}
	before := procScans.Load()
	var wg sync.WaitGroup
	errs := make(chan string, n)
	for _, c := range conns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// The client side: the server's accepted end.
			if uid, ok := LoopbackPeerUID(c.LocalAddr(), c.RemoteAddr()); !ok || uid != os.Getuid() {
				errs <- fmt.Sprintf("%v: %d, %v", c.LocalAddr(), uid, ok)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	scans := procScans.Load() - before
	t.Logf("%d concurrent lookups, %d scans", n, scans)
	if scans < 1 || scans >= n {
		t.Errorf("%d scans for %d concurrent lookups", scans, n)
	}
	// Sequential lookups each get a scan of their own (fresh tables).
	before = procScans.Load()
	for _, c := range conns[:3] {
		checkOwner(t, "sequential", c.LocalAddr(), c.RemoteAddr(), os.Getuid())
	}
	if got := procScans.Load() - before; got != 3 {
		t.Errorf("3 sequential lookups made %d scans", got)
	}
}

// TestLoopbackPeerUIDManyTimeWait: with tens of thousands of TIME_WAIT
// sockets in the tables, a lookup stays a constant-time netlink lookup instead of a
// scan of /proc/net/tcp. Opt-in (it makes CHIMERALINK_TEST_TIMEWAIT connections, e.g.
// 30000).
func TestLoopbackPeerUIDManyTimeWait(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("CHIMERALINK_TEST_TIMEWAIT"))
	if n <= 0 {
		t.Skip("set CHIMERALINK_TEST_TIMEWAIT=<connections> to run")
	}
	sink := listenLoopback(t, "tcp4", "127.0.0.1:0")
	go func() {
		for {
			c, err := sink.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(io.Discard, c); c.Close() }()
		}
	}()
	var wg sync.WaitGroup
	sem := make(chan struct{}, 200)
	for i := 0; i < n; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			c, err := net.Dial("tcp4", sink.Addr().String())
			if err == nil {
				c.Close() // the client closes first: its end stays in TIME_WAIT
			}
		}()
	}
	wg.Wait()
	time.Sleep(200 * time.Millisecond)
	data, _ := os.ReadFile(procNetTCP)
	t.Logf("/proc/net/tcp has %d lines", bytes.Count(data, []byte("\n")))

	ln := listenLoopback(t, "tcp4", "127.0.0.1:0")
	c, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s := acceptOne(t, ln)
	timeLookups := func() time.Duration {
		var ds []time.Duration
		for range 21 {
			start := time.Now()
			checkOwner(t, "with many TIME_WAIT sockets", s.LocalAddr(), s.RemoteAddr(), os.Getuid())
			ds = append(ds, time.Since(start))
		}
		slices.Sort(ds)
		return ds[len(ds)/2]
	}
	before := procScans.Load()
	nl := timeLookups()
	if procScans.Load() != before {
		t.Error("netlink lookups scanned /proc")
	}
	withoutNetlink(t)
	proc := timeLookups()
	t.Logf("median lookup: netlink %v, /proc scan %v", nl, proc)
	if nl > 5*time.Millisecond || nl*5 > proc {
		t.Errorf("netlink lookup %v is not much faster than a /proc scan (%v)", nl, proc)
	}
}

// TestLoopbackPeerUIDTables checks which tables the /proc fallback reads, with fixtures.
func TestLoopbackPeerUIDTables(t *testing.T) {
	if binary.NativeEndian.Uint16([]byte{1, 0}) != 1 {
		t.Skip("the fixtures are little-endian")
	}
	withoutNetlink(t)
	dir := t.TempDir()
	tcp, tcp6 := filepath.Join(dir, "tcp"), filepath.Join(dir, "tcp6")
	if err := os.WriteFile(tcp, []byte(procNetTCPFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tcp6, []byte(procNetTCP6Fixture), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTCP, oldTCP6 := procNetTCP, procNetTCP6
	t.Cleanup(func() { procNetTCP, procNetTCP6 = oldTCP, oldTCP6 })
	procNetTCP, procNetTCP6 = tcp, tcp6

	addr := func(s string) *net.TCPAddr { return net.TCPAddrFromAddrPort(netip.MustParseAddrPort(s)) }
	server4, server6 := addr("127.0.0.1:47475"), addr("[::1]:47475")
	check := func(what string, local, remote net.Addr, wantUID int, wantOK bool) {
		t.Helper()
		if uid, ok := LoopbackPeerUID(local, remote); uid != wantUID || ok != wantOK {
			t.Errorf("%s: LoopbackPeerUID = %d, %v; want %d, %v", what, uid, ok, wantUID, wantOK)
		}
	}
	check("IPv4 client in tcp", server4, addr("127.0.0.1:54321"), 65534, true)
	check("IPv4-mapped client in tcp6", server4, addr("127.0.0.1:54323"), 1002, true)
	check("IPv4-mapped server address", addr("[::ffff:127.0.0.1]:47475"), addr("[::ffff:127.0.0.1]:54321"), 65534, true)
	check("IPv6 client in tcp6", server6, addr("[::1]:54321"), 1001, true)
	check("TIME_WAIT client", server4, addr("127.0.0.1:54322"), 0, false)
	check("client side: the server's end", addr("127.0.0.1:54321"), server4, 1000, true)

	procNetTCP = filepath.Join(dir, "missing")
	check("IPv4-mapped client without tcp", server4, addr("127.0.0.1:54323"), 1002, true)
	check("IPv4 client without tcp", server4, addr("127.0.0.1:54321"), 0, false)
	procNetTCP6 = filepath.Join(dir, "missing6")
	check("no tables", server6, addr("[::1]:54321"), 0, false)
}
