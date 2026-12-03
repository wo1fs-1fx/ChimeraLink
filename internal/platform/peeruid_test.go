package platform

import (
	"encoding/binary"
	"net"
	"net/netip"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// The /proc/net/tcp parser and the owner rules run on every OS (sockdiag_test.go checks
// the netlink messages); peeruid_linux_test.go checks real sockets.

// procNetTCPFixture is a /proc/net/tcp listing of a little-endian kernel: the UI
// listener on 127.0.0.1:47475 (0xB973), the server's end of a connection from port
// 54321 (0xD431), the client's end of it (uid 65534), and the client's end of an older
// connection from port 54322 in TIME_WAIT (uid 0, inode 0).
const procNetTCPFixture = `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 0100007F:B973 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 41721 1 0000000000000000 100 0 0 10 0
   1: 0100007F:B973 0100007F:D431 01 00000000:00000000 00:00000000 00000000  1000        0 41722 1 0000000000000000 20 4 30 10 -1
   2: 0100007F:D431 0100007F:B973 01 00000000:00000000 00:00000000 00000000 65534        0 41723 1 0000000000000000 20 4 29 10 -1
   3: 0100007F:D432 0100007F:B973 06 00000000:00000000 03:00001770 00000000     0        0 0 3 0000000000000000
`

// procNetTCP6Fixture is a /proc/net/tcp6 listing of a little-endian kernel: the
// listener on [::1]:47475, a client on [::1]:54321 (uid 1001), and a dual-stack client
// socket connected to 127.0.0.1:47475 from port 54323 (IPv4-mapped addresses, uid 1002).
const procNetTCP6Fixture = `  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000000000000000000001000000:B973 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 52540 1 0000000000000000 100 0 0 10 0
   1: 00000000000000000000000001000000:D431 00000000000000000000000001000000:B973 01 00000000:00000000 00:00000000 00000000  1001        0 52541 1 0000000000000000 20 4 30 10 -1
   2: 0000000000000000FFFF00000100007F:D433 0000000000000000FFFF00000100007F:B973 01 00000000:00000000 00:00000000 00000000  1002        0 52542 1 0000000000000000 20 4 30 10 -1
`

// fixtureLines returns the socket lines of a fixture (without the header).
func fixtureLines(fixture string) []string {
	return strings.Split(strings.TrimSpace(fixture), "\n")[1:]
}

func TestParseProcNetTCPLine(t *testing.T) {
	ap := netip.MustParseAddrPort
	le, be := binary.LittleEndian, binary.BigEndian
	tcp, tcp6 := fixtureLines(procNetTCPFixture), fixtureLines(procNetTCP6Fixture)
	for _, tt := range []struct {
		name  string
		line  string
		order binary.ByteOrder
		want  sockEntry
	}{
		{"IPv4 listener", tcp[0], le, sockEntry{ap("127.0.0.1:47475"), ap("0.0.0.0:0"), 0x0A, 1000, 41721}},
		{"IPv4 client", tcp[2], le, sockEntry{ap("127.0.0.1:54321"), ap("127.0.0.1:47475"), 1, 65534, 41723}},
		{"IPv4 TIME_WAIT", tcp[3], le, sockEntry{ap("127.0.0.1:54322"), ap("127.0.0.1:47475"), 6, 0, 0}},
		{"IPv6 listener", tcp6[0], le, sockEntry{ap("[::1]:47475"), ap("[::]:0"), 0x0A, 1000, 52540}},
		{"IPv6 client", tcp6[1], le, sockEntry{ap("[::1]:54321"), ap("[::1]:47475"), 1, 1001, 52541}},
		{"IPv4-mapped client", tcp6[2], le, sockEntry{ap("127.0.0.1:54323"), ap("127.0.0.1:47475"), 1, 1002, 52542}},
		{"LAN address", "  9: 1401A8C0:0016 0501A8C0:C350 01 00000000:00000000 00:00000000 00000000  1000 0 7 1", le,
			sockEntry{ap("192.168.1.20:22"), ap("192.168.1.5:50000"), 1, 1000, 7}},
		// A big-endian kernel prints the address words in network byte order.
		{"IPv4 big-endian", "   2: 7F000001:D431 7F000001:B973 01 00000000:00000000 00:00000000 00000000 65534 0 41723 1", be,
			sockEntry{ap("127.0.0.1:54321"), ap("127.0.0.1:47475"), 1, 65534, 41723}},
		{"IPv6 big-endian", "   1: 00000000000000000000000000000001:D431 00000000000000000000000000000001:B973 01 00000000:00000000 00:00000000 00000000 1001 0 52541 1", be,
			sockEntry{ap("[::1]:54321"), ap("[::1]:47475"), 1, 1001, 52541}},
		{"IPv4-mapped big-endian", "   2: 00000000000000000000FFFF7F000001:D433 00000000000000000000FFFF7F000001:B973 01 00000000:00000000 00:00000000 00000000 1002 0 52542 1", be,
			sockEntry{ap("127.0.0.1:54323"), ap("127.0.0.1:47475"), 1, 1002, 52542}},
		{"largest uid", "   2: 0100007F:D431 0100007F:B973 01 00000000:00000000 00:00000000 00000000 4294967294 0 41723 1", le,
			sockEntry{ap("127.0.0.1:54321"), ap("127.0.0.1:47475"), 1, 4294967294, 41723}},
	} {
		got, ok := parseProcNetTCPLine(tt.line, tt.order)
		if !ok || got != tt.want {
			t.Errorf("%s: parseProcNetTCPLine = %+v, %v; want %+v", tt.name, got, ok, tt.want)
		}
	}
}

func TestParseProcNetTCPLineMalformed(t *testing.T) {
	good := strings.Fields("2: 0100007F:D431 0100007F:B973 01 00000000:00000000 00:00000000 00000000 65534 0 41723 1")
	if _, ok := parseProcNetTCPLine(strings.Join(good, " "), binary.LittleEndian); !ok {
		t.Fatal("the reference line does not parse")
	}
	// with returns the reference line with field i replaced by v (and so on).
	with := func(iv ...any) string {
		f := slices.Clone(good)
		for k := 0; k < len(iv); k += 2 {
			f[iv[k].(int)] = iv[k+1].(string)
		}
		return "   " + strings.Join(f, " ")
	}
	for _, tt := range []struct{ why, line string }{
		{"empty", ""},
		{"blank", "   "},
		{"IPv4 header", strings.Split(procNetTCPFixture, "\n")[0]},
		{"IPv6 header", strings.Split(procNetTCP6Fixture, "\n")[0]},
		{"too few fields", strings.Join(good[:9], " ")},
		{"slot without colon", with(0, "2")},
		{"slot not a number", with(0, "x:")},
		{"bad hex digit", with(1, "0100007G:D431")},
		{"7-digit address", with(1, "100007F:D431", 2, "100007F:B973")},
		{"31-digit address", with(1, "0000000000000000FFFF00000100007:D433", 2, "0000000000000000FFFF00000100007:B973")},
		{"5-digit port", with(1, "0100007F:D4310")},
		{"3-digit port", with(1, "0100007F:D43")},
		{"sign in port", with(1, "0100007F:+431")},
		{"address without port", with(1, "0100007FD431")},
		{"remote without port", with(2, "0100007F")},
		{"IPv4 and IPv6 columns", with(2, "00000000000000000000000001000000:B973")},
		{"1-digit state", with(3, "1")},
		{"bad state", with(3, "0G")},
		{"negative uid", with(7, "-1")},
		{"uid not a number", with(7, "nobody")},
		{"uid over 32 bits", with(7, "4294967296")},
		{"negative inode", with(9, "-5")},
		{"inode not a number", with(9, "x")},
	} {
		if e, ok := parseProcNetTCPLine(tt.line, binary.LittleEndian); ok {
			t.Errorf("%s: parseProcNetTCPLine(%q) = %+v, want not ok", tt.why, tt.line, e)
		}
	}
}

func TestScanProcNetTCP(t *testing.T) {
	ap := netip.MustParseAddrPort
	server := ap("127.0.0.1:47475")
	all := map[uint16]bool{0xB973: true, 0xD431: true, 0xD432: true, 0xD433: true}
	tcp := scanProcNetTCP(strings.NewReader(procNetTCPFixture), all, binary.LittleEndian)
	tcp6 := scanProcNetTCP(strings.NewReader(procNetTCP6Fixture), all, binary.LittleEndian)
	if len(tcp) != 4 || len(tcp6) != 3 {
		t.Fatalf("scan kept %d and %d entries, want every socket line (4 and 3)", len(tcp), len(tcp6))
	}
	// Only the lines of the wanted local ports are kept (and parsed).
	if got := scanProcNetTCP(strings.NewReader(procNetTCPFixture), map[uint16]bool{0xD431: true}, binary.LittleEndian); len(got) != 1 || got[0].local != ap("127.0.0.1:54321") {
		t.Fatalf("port filter: %+v", got)
	}
	if got := scanProcNetTCP(strings.NewReader(""), all, binary.LittleEndian); len(got) != 0 {
		t.Fatalf("empty listing: %+v", got)
	}
	for _, tt := range []struct {
		name          string
		entries       []sockEntry
		local, remote netip.AddrPort
		uid           int
		inode         uint64
		ok            bool
	}{
		{"IPv4 client", tcp, ap("127.0.0.1:54321"), server, 65534, 41723, true},
		{"server's own end", tcp, server, ap("127.0.0.1:54321"), 1000, 41722, true},
		{"TIME_WAIT (no process holds it)", tcp, ap("127.0.0.1:54322"), server, 0, 0, true},
		{"unknown port", tcp, ap("127.0.0.1:54399"), server, 0, 0, false},
		{"other server port", tcp, ap("127.0.0.1:54321"), ap("127.0.0.1:47476"), 0, 0, false},
		{"IPv6 client", tcp6, ap("[::1]:54321"), ap("[::1]:47475"), 1001, 52541, true},
		{"IPv4-mapped client", tcp6, ap("127.0.0.1:54323"), server, 1002, 52542, true},
		{"IPv4 client not in tcp6", tcp6, ap("127.0.0.1:54321"), server, 0, 0, false},
	} {
		e, ok := findSocket(tt.entries, tt.local, tt.remote)
		if ok != tt.ok || e.uid != tt.uid || e.inode != tt.inode {
			t.Errorf("%s: findSocket = %+v, %v; want uid %d inode %d, %v", tt.name, e, ok, tt.uid, tt.inode, tt.ok)
		}
	}
	// A TIME_WAIT leftover sharing the 4-tuple of a live connection does not hide it.
	live := sockEntry{local: ap("127.0.0.1:54322"), remote: server, state: tcpEstablished, uid: 1000, inode: 7}
	if e, ok := findSocket(append(slices.Clone(tcp), live), live.local, live.remote); !ok || e != live {
		t.Errorf("findSocket with a TIME_WAIT twin = %+v, %v", e, ok)
	}
}

func TestProcLocalPort(t *testing.T) {
	for _, tt := range []struct {
		line string
		port uint16
		ok   bool
	}{
		{fixtureLines(procNetTCPFixture)[0], 0xB973, true},
		{fixtureLines(procNetTCP6Fixture)[2], 0xD433, true},
		{"9: 1401A8C0:0016 0501A8C0:C350 01", 22, true},
		{strings.Split(procNetTCPFixture, "\n")[0], 0, false}, // header
		{"", 0, false},
		{"   0:", 0, false},
		{"   0: 0100007F", 0, false},
		{"   0: 0100007F:B97 00000000:0000", 0, false},
		{"   0: 0100007F:B97G 00000000:0000", 0, false},
	} {
		if port, ok := procLocalPort(tt.line); port != tt.port || ok != tt.ok {
			t.Errorf("procLocalPort(%q) = %#x, %v; want %#x, %v", tt.line, port, ok, tt.port, tt.ok)
		}
	}
}

func TestOwnerOf(t *testing.T) {
	ap := netip.MustParseAddrPort
	server := ap("127.0.0.1:47475")
	listener := sockEntry{local: server, remote: ap("0.0.0.0:0"), state: tcpListen, uid: 1000, inode: 9}
	lookups := 0
	find := func(addr netip.AddrPort) (sockEntry, bool) {
		lookups++
		return bestListener([]sockEntry{listener}, addr)
	}
	for _, tt := range []struct {
		name    string
		s       sockEntry
		uid     int
		ok      bool
		lookups int
	}{
		{"held", sockEntry{local: ap("127.0.0.1:5000"), remote: server, state: tcpEstablished, uid: 1002, inode: 5}, 1002, true, 0},
		{"held by root", sockEntry{local: ap("127.0.0.1:5000"), remote: server, state: tcpEstablished, uid: 0, inode: 5}, 0, true, 0},
		{"TIME_WAIT", sockEntry{local: ap("127.0.0.1:5000"), remote: server, state: tcpTimeWait}, 0, false, 0},
		{"orphaned after close", sockEntry{local: ap("127.0.0.1:5000"), remote: server, state: 0x05, uid: 1002}, 0, false, 0},
		// The server's end of a connection it has not accepted yet: its listener's owner.
		{"not accepted yet", sockEntry{local: server, remote: ap("127.0.0.1:5000"), state: tcpEstablished}, 1000, true, 1},
		{"request socket", sockEntry{local: server, remote: ap("127.0.0.1:5000"), state: tcpSynRecv}, 1000, true, 1},
		{"no listener", sockEntry{local: ap("127.0.0.1:5000"), remote: server, state: tcpEstablished}, 0, false, 1},
	} {
		lookups = 0
		uid, ok := ownerOf(tt.s, find)
		if uid != tt.uid || ok != tt.ok || lookups != tt.lookups {
			t.Errorf("%s: ownerOf = %d, %v (%d listener lookups); want %d, %v (%d)", tt.name, uid, ok, lookups, tt.uid, tt.ok, tt.lookups)
		}
	}
	// A listener nobody holds (being closed) is no owner.
	gone := listener
	gone.inode = 0
	if uid, ok := ownerOf(sockEntry{local: server, state: tcpEstablished}, func(netip.AddrPort) (sockEntry, bool) { return gone, true }); ok {
		t.Errorf("listener without a process: ownerOf = %d, ok", uid)
	}
}

// The kernel reads a socket's uid and its inode one after the other, so the server's
// end of a connection accepted between the two reads comes back held by uid 0. An
// answer that names another user is checked with a second lookup, which then sees the
// accepted socket's real owner; one that names us, or no one, is used at once.
func TestConfirmOwnerLooksAgainAtAnotherUser(t *testing.T) {
	const me = 1000
	type answer struct {
		uid int
		ok  bool
	}
	for _, tt := range []struct {
		name    string
		answers []answer
		uid     int
		ok      bool
		lookups int
	}{
		{"ours", []answer{{me, true}}, me, true, 1},
		{"unknown", []answer{{0, false}}, 0, false, 1},
		{"accepted during the lookup", []answer{{0, true}, {me, true}}, me, true, 2},
		{"another user's", []answer{{1001, true}, {1001, true}}, 1001, true, 2},
		{"root's", []answer{{0, true}, {0, true}}, 0, true, 2},
		{"gone before the second lookup", []answer{{0, true}, {0, false}}, 0, true, 2},
	} {
		lookups := 0
		uid, ok := confirmOwner(me, func() (int, bool) {
			a := tt.answers[min(lookups, len(tt.answers)-1)]
			lookups++
			return a.uid, a.ok
		})
		if uid != tt.uid || ok != tt.ok || lookups != tt.lookups {
			t.Errorf("%s: confirmOwner = %d, %v after %d lookups; want %d, %v after %d", tt.name, uid, ok, lookups, tt.uid, tt.ok, tt.lookups)
		}
	}
}

func TestBestListener(t *testing.T) {
	ap := netip.MustParseAddrPort
	l := func(addr string, uid int) sockEntry {
		return sockEntry{local: ap(addr), state: tcpListen, uid: uid, inode: uint64(uid) + 1}
	}
	exact, any4, any6, other := l("127.0.0.1:47475", 1), l("0.0.0.0:47475", 2), l("[::]:47475", 3), l("127.0.0.2:47475", 4)
	conn := sockEntry{local: ap("127.0.0.1:47475"), remote: ap("127.0.0.1:5000"), state: tcpEstablished, uid: 9, inode: 10}
	for _, tt := range []struct {
		name    string
		entries []sockEntry
		addr    string
		uid     int
	}{
		{"exact first", []sockEntry{any6, any4, exact, conn}, "127.0.0.1:47475", 1},
		{"IPv4 wildcard", []sockEntry{any6, other, any4, conn}, "127.0.0.1:47475", 2},
		{"dual-stack wildcard", []sockEntry{other, any6, conn}, "127.0.0.1:47475", 3},
		{"another address only", []sockEntry{other, conn}, "127.0.0.1:47475", -1},
		{"IPv6 address", []sockEntry{any4, any6}, "[::1]:47475", 3},
		{"IPv6 exact", []sockEntry{any6, l("[::1]:47475", 5)}, "[::1]:47475", 5},
		{"other port", []sockEntry{l("127.0.0.1:47476", 6)}, "127.0.0.1:47475", -1},
		{"not listening", []sockEntry{conn}, "127.0.0.1:47475", -1},
		{"no process", []sockEntry{{local: ap("127.0.0.1:47475"), state: tcpListen, uid: 7}}, "127.0.0.1:47475", -1},
	} {
		e, ok := bestListener(tt.entries, ap(tt.addr))
		if (tt.uid < 0) == ok || (ok && e.uid != tt.uid) {
			t.Errorf("%s: bestListener = %+v, %v; want uid %d", tt.name, e, ok, tt.uid)
		}
	}
}

// fakeAddr is a net.Addr of a type LoopbackPeerUID does not know.
type fakeAddr struct{ network, s string }

func (a fakeAddr) Network() string { return a.network }
func (a fakeAddr) String() string  { return a.s }

func TestLoopbackPair(t *testing.T) {
	lo4 := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 47475} // 16-byte form
	for _, tt := range []struct {
		name          string
		local, remote net.Addr
		l, r          string // "" = not ok
	}{
		{"IPv4", lo4, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1).To4(), Port: 54321}, "127.0.0.1:47475", "127.0.0.1:54321"},
		{"IPv4-mapped", &net.TCPAddr{IP: net.ParseIP("::ffff:127.0.0.1"), Port: 47475}, &net.TCPAddr{IP: net.ParseIP("::ffff:127.0.0.2"), Port: 2}, "127.0.0.1:47475", "127.0.0.2:2"},
		{"IPv6 with zone", &net.TCPAddr{IP: net.IPv6loopback, Port: 47475, Zone: "lo"}, &net.TCPAddr{IP: net.IPv6loopback, Port: 54321}, "[::1]:47475", "[::1]:54321"},
		{"other tcp Addr type", fakeAddr{"tcp", "127.0.0.1:47475"}, fakeAddr{"tcp6", "[::ffff:127.0.0.1]:3"}, "127.0.0.1:47475", "127.0.0.1:3"},
		// A local client may connect to 127.0.0.1 from one of the machine's other
		// addresses: only the local end must be loopback.
		{"LAN client", lo4, &net.TCPAddr{IP: net.IPv4(192, 168, 1, 5), Port: 54321}, "127.0.0.1:47475", "192.168.1.5:54321"},
		{"IPv4-mapped LAN client", lo4, &net.TCPAddr{IP: net.ParseIP("::ffff:172.17.0.3"), Port: 3}, "127.0.0.1:47475", "172.17.0.3:3"},
		{"IPv6 global client", &net.TCPAddr{IP: net.IPv6loopback, Port: 47475}, &net.TCPAddr{IP: net.ParseIP("2001:db8::5"), Port: 4}, "[::1]:47475", "[2001:db8::5]:4"},
		{"LAN server", &net.TCPAddr{IP: net.IPv4(192, 168, 1, 20), Port: 47475}, lo4, "", ""},
		{"LAN both", &net.TCPAddr{IP: net.IPv4(192, 168, 1, 20), Port: 47475}, &net.TCPAddr{IP: net.IPv4(192, 168, 1, 5), Port: 54321}, "", ""},
		{"mixed families", lo4, &net.TCPAddr{IP: net.ParseIP("2001:db8::5"), Port: 4}, "", ""},
		{"unspecified client", lo4, &net.TCPAddr{IP: net.IPv4zero, Port: 4}, "", ""},
		{"multicast client", lo4, &net.TCPAddr{IP: net.IPv4(224, 0, 0, 1), Port: 4}, "", ""},
		{"port 0", lo4, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}, "", ""},
		{"UDP", lo4, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5}, "", ""},
		{"Unix socket", lo4, &net.UnixAddr{Name: "/run/x", Net: "unix"}, "", ""},
		{"udp Addr type", lo4, fakeAddr{"udp", "127.0.0.1:5"}, "", ""},
		{"garbage", lo4, fakeAddr{"tcp", "localhost:5"}, "", ""},
		{"nil", lo4, nil, "", ""},
		{"nil TCPAddr", (*net.TCPAddr)(nil), lo4, "", ""},
		{"no IP", lo4, &net.TCPAddr{Port: 5}, "", ""},
	} {
		l, r, ok := loopbackPair(tt.local, tt.remote)
		if tt.l == "" {
			if ok {
				t.Errorf("%s: loopbackPair = %v, %v, ok; want not ok", tt.name, l, r)
			}
			if uid, ok := LoopbackPeerUID(tt.local, tt.remote); ok {
				t.Errorf("%s: LoopbackPeerUID = %d, ok", tt.name, uid)
			}
			continue
		}
		if !ok || l.String() != tt.l || r.String() != tt.r {
			t.Errorf("%s: loopbackPair = %v, %v, %v; want %s, %s", tt.name, l, r, ok, tt.l, tt.r)
		}
	}
}

func TestLoopbackPeerUIDElsewhere(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("peeruid_linux_test.go")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if uid, ok := LoopbackPeerUID(s.LocalAddr(), s.RemoteAddr()); ok {
		t.Fatalf("LoopbackPeerUID on %s = %d, ok; want unknown", runtime.GOOS, uid)
	}
	if LoopbackPeerUIDWorks() {
		t.Fatalf("LoopbackPeerUIDWorks on %s", runtime.GOOS)
	}
}
