package platform

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net/netip"
	"slices"
	"testing"
)

// The NETLINK_SOCK_DIAG messages, checked byte by byte on every OS; peeruid_linux_test.go
// talks to a real kernel.

func TestSockDiagRequest(t *testing.T) {
	ap := netip.MustParseAddrPort
	q4 := diagQuery{family: diagAFInet, local: ap("172.17.0.3:54321"), remote: ap("127.0.0.1:47475"), ifindex: 0}
	q6 := diagQuery{family: diagAFInet6, local: ap("172.17.0.3:54321"), remote: ap("127.0.0.1:47475"), ifindex: diagLoopbackIf}
	for _, tt := range []struct {
		name  string
		q     diagQuery
		order binary.ByteOrder
		want  string // hex, spaces ignored
	}{
		{"IPv4, little-endian host", q4, binary.LittleEndian, "48000000 1400 0100 07000000 00000000" + // nlmsghdr
			"02 06 00 00 ffffffff" + // family, protocol, ext, pad, states
			"d431 b973" + // ports (network order)
			"ac110003 000000000000000000000000" + "7f000001 000000000000000000000000" +
			"00000000 ffffffff ffffffff"}, // interface, no cookie
		{"IPv4-mapped, big-endian host", q6, binary.BigEndian, "00000048 0014 0001 00000007 00000000" +
			"0a 06 00 00 ffffffff" +
			"d431 b973" +
			"00000000000000000000ffff ac110003" + "00000000000000000000ffff 7f000001" +
			"00000001 ffffffff ffffffff"},
	} {
		want, err := hex.DecodeString(string(bytes.ReplaceAll([]byte(tt.want), []byte(" "), nil)))
		if err != nil {
			t.Fatal(err)
		}
		if got := sockDiagRequest(tt.q, 7, tt.order); !bytes.Equal(got, want) {
			t.Errorf("%s:\n got %x\nwant %x", tt.name, got, want)
		}
	}
	if n := len(sockDiagRequest(q4, 1, binary.LittleEndian)); n != 72 { // nlmsghdr + inet_diag_req_v2
		t.Errorf("request length %d", n)
	}
	// IPv6 addresses go out as they are.
	q := diagQuery{family: diagAFInet6, local: ap("[2001:db8::5]:1"), remote: ap("[::1]:2")}
	req := sockDiagRequest(q, 1, binary.LittleEndian)
	if src, dst := req[28:44], req[44:60]; !bytes.Equal(src, q.local.Addr().AsSlice()) || !bytes.Equal(dst, q.remote.Addr().AsSlice()) {
		t.Errorf("IPv6 addresses %x %x", src, dst)
	}
}

func TestDiagQueries(t *testing.T) {
	ap := netip.MustParseAddrPort
	type fi struct {
		family  uint8
		ifindex uint32
	}
	forms := func(qs []diagQuery) []fi {
		var out []fi
		for _, q := range qs {
			out = append(out, fi{q.family, q.ifindex})
		}
		return out
	}
	v4 := diagQueries(ap("172.17.0.3:1"), ap("127.0.0.1:2"))
	if got, want := forms(v4), []fi{{diagAFInet, 0}, {diagAFInet, 1}, {diagAFInet6, 0}, {diagAFInet6, 1}}; !slices.Equal(got, want) {
		t.Errorf("IPv4 queries %v, want %v", got, want)
	}
	for _, q := range v4 {
		if q.local != ap("172.17.0.3:1") || q.remote != ap("127.0.0.1:2") {
			t.Errorf("query %+v", q)
		}
	}
	if got, want := forms(diagQueries(ap("[::1]:1"), ap("[::1]:2"))), []fi{{diagAFInet6, 0}, {diagAFInet6, 1}}; !slices.Equal(got, want) {
		t.Errorf("IPv6 queries %v, want %v", got, want)
	}
}

// diagMsg builds a netlink message of type typ for seq with payload, padded to 4 bytes
// as the kernel does.
func diagMsg(order binary.ByteOrder, typ uint16, seq uint32, payload []byte) []byte {
	b := make([]byte, nlmsgHdrLen, nlmsgHdrLen+len(payload)+3)
	order.PutUint32(b[0:], uint32(nlmsgHdrLen+len(payload)))
	order.PutUint16(b[4:], typ)
	order.PutUint32(b[8:], seq)
	b = append(b, payload...)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}

// inetDiagMsg builds a struct inet_diag_msg (plus a trailing attribute) for s.
func inetDiagMsg(order binary.ByteOrder, family uint8, s sockEntry) []byte {
	p := make([]byte, inetDiagMsgLen, inetDiagMsgLen+8)
	p[0], p[1] = family, s.state
	binary.BigEndian.PutUint16(p[4:], s.local.Port())
	binary.BigEndian.PutUint16(p[6:], s.remote.Port())
	putDiagAddr(p[8:24], family, s.local.Addr())
	putDiagAddr(p[24:40], family, s.remote.Addr())
	order.PutUint32(p[40:], 0)          // idiag_if
	order.PutUint32(p[44:], 0xdeadbeef) // cookie
	order.PutUint32(p[64:], uint32(s.uid))
	order.PutUint32(p[68:], uint32(s.inode))
	return append(p, 8, 0, 8, 0, 3, 0, 0, 0) // INET_DIAG_SHUTDOWN, as the kernel adds
}

// diagErr builds an NLMSG_ERROR payload with error code e.
func diagErr(order binary.ByteOrder, e int32) []byte {
	p := make([]byte, 4+nlmsgHdrLen)
	order.PutUint32(p, uint32(e))
	return p
}

func TestParseSockDiagReply(t *testing.T) {
	ap := netip.MustParseAddrPort
	le := binary.LittleEndian
	client := sockEntry{local: ap("172.17.0.3:54321"), remote: ap("127.0.0.1:47475"), state: tcpEstablished, uid: 1002, inode: 4242}
	listener := sockEntry{local: ap("0.0.0.0:47475"), remote: ap("0.0.0.0:0"), state: tcpListen, uid: 1000, inode: 77}
	enoent := diagMsg(le, nlmsgError, 5, diagErr(le, -2))
	cat := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	for _, tt := range []struct {
		name     string
		b        []byte
		order    binary.ByteOrder
		want     diagAnswer
		complete bool
	}{
		{"IPv4 socket", diagMsg(le, sockDiagByFamily, 5, inetDiagMsg(le, diagAFInet, client)), le, diagAnswer{found: true, sock: client}, true},
		{"dual-stack socket (IPv4-mapped)", diagMsg(le, sockDiagByFamily, 5, inetDiagMsg(le, diagAFInet6, client)), le, diagAnswer{found: true, sock: client}, true},
		{"big-endian host", diagMsg(binary.BigEndian, sockDiagByFamily, 5, inetDiagMsg(binary.BigEndian, diagAFInet, client)), binary.BigEndian, diagAnswer{found: true, sock: client}, true},
		{"listener", diagMsg(le, sockDiagByFamily, 5, inetDiagMsg(le, diagAFInet6, listener)), le, diagAnswer{found: true, sock: listener}, true},
		{"no such socket", enoent, le, diagAnswer{errno: 2}, true},
		{"other error", diagMsg(le, nlmsgError, 5, diagErr(le, -95)), le, diagAnswer{errno: 95}, true},
		{"done", diagMsg(le, nlmsgDone, 5, []byte{0, 0, 0, 0}), le, diagAnswer{}, true},
		{"older answers and an acknowledgement first", cat(
			diagMsg(le, nlmsgError, 4, diagErr(le, -2)),
			diagMsg(le, sockDiagByFamily, 3, inetDiagMsg(le, diagAFInet, listener)),
			diagMsg(le, nlmsgError, 5, diagErr(le, 0)),
			diagMsg(le, sockDiagByFamily, 5, inetDiagMsg(le, diagAFInet, client))), le, diagAnswer{found: true, sock: client}, true},
		{"only other answers", cat(diagMsg(le, nlmsgError, 4, diagErr(le, -2)), diagMsg(le, 99, 5, []byte{1})), le, diagAnswer{}, false},
		{"nothing", nil, le, diagAnswer{}, false},
	} {
		got, complete, err := parseSockDiagReply(tt.b, 5, tt.order)
		if err != nil || got != tt.want || complete != tt.complete {
			t.Errorf("%s: parseSockDiagReply = %+v, %v, %v; want %+v, %v", tt.name, got, complete, err, tt.want, tt.complete)
		}
	}

	good := diagMsg(le, sockDiagByFamily, 5, inetDiagMsg(le, diagAFInet, client))
	badFamily := slices.Clone(good)
	badFamily[nlmsgHdrLen] = 1 // AF_UNIX
	tooLong := slices.Clone(good)
	le.PutUint32(tooLong, uint32(len(good)+4))
	tooShort := slices.Clone(good)
	le.PutUint32(tooShort, 8)
	for _, tt := range []struct {
		name string
		b    []byte
	}{
		{"header cut", good[:10]},
		{"length beyond the data", tooLong},
		{"length below the header", tooShort},
		{"short inet_diag_msg", diagMsg(le, sockDiagByFamily, 5, make([]byte, inetDiagMsgLen-1))},
		{"unknown family", badFamily},
		{"short error", diagMsg(le, nlmsgError, 5, []byte{1, 2})},
		{"positive error", diagMsg(le, nlmsgError, 5, diagErr(le, 2))},
		{"trailing garbage", append(diagMsg(le, nlmsgError, 4, diagErr(le, -2)), 1, 2, 3)},
	} {
		if got, complete, err := parseSockDiagReply(tt.b, 5, le); !errors.Is(err, errDiagMalformed) {
			t.Errorf("%s: parseSockDiagReply = %+v, %v, %v; want errDiagMalformed", tt.name, got, complete, err)
		}
	}
}
