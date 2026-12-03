package discovery

import (
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"chimeralink/internal/protocol"
)

func TestNormalizeAddr(t *testing.T) {
	tests := []struct {
		in      string
		port    int
		want    string
		wantErr bool
	}{
		{in: "1.2.3.4", port: 47474, want: "1.2.3.4:47474"},
		{in: " 1.2.3.4:5 ", port: 47474, want: "1.2.3.4:5"},
		{in: "192.168.1.40", port: 0, want: "192.168.1.40:47474"}, // invalid default → DefaultPort
		{in: "192.168.1.40:65535", port: 1, want: "192.168.1.40:65535"},
		{in: "[1.2.3.4]:5", port: 1, want: "1.2.3.4:5"},
		{in: "[1.2.3.4]", port: 7, want: "1.2.3.4:7"},
		{in: "::ffff:1.2.3.4", port: 9, want: "1.2.3.4:9"},
		{in: "127.0.0.1", port: 9, want: "127.0.0.1:9"},
		{in: "169.254.10.20:80", port: 9, want: "169.254.10.20:80"},
		{in: "localhost", port: 8, want: "127.0.0.1:8"},
		{in: "localhost:5", port: 8, want: "127.0.0.1:5"},
		{in: "", wantErr: true},
		{in: "   ", wantErr: true},
		{in: "1.2.3.4:0", wantErr: true},
		{in: "1.2.3.4:65536", wantErr: true},
		{in: "1.2.3.4:abc", wantErr: true},
		{in: "1.2.3.4:+5", wantErr: true},
		{in: "1.2.3.4:", wantErr: true},
		{in: "1.2.3.4:5:6", wantErr: true},
		{in: ":5", wantErr: true},
		{in: "::1", wantErr: true},
		{in: "[::1]:5", wantErr: true},
		{in: "[::1]", wantErr: true},
		{in: "fe80::1%en0", wantErr: true},
		{in: "256.1.1.1", wantErr: true},
		{in: "1.2.3", wantErr: true},
		{in: "0.0.0.0", wantErr: true},
		{in: "224.0.0.1", wantErr: true},
		{in: "239.255.74.74:47474", wantErr: true},
		{in: "255.255.255.255", wantErr: true},
		{in: "http://1.2.3.4", wantErr: true},
		{in: "host name", wantErr: true},
		{in: "-bad.example", wantErr: true},
		{in: "a..b", wantErr: true},
		{in: "[foo]", wantErr: true},
		{in: "foo/bar", wantErr: true},
		{in: "ünïcode.example", wantErr: true},
		{in: strings.Repeat("a", 400), wantErr: true},
	}
	for _, tc := range tests {
		got, err := NormalizeAddr(tc.in, tc.port)
		if tc.wantErr {
			if err == nil {
				t.Errorf("NormalizeAddr(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("NormalizeAddr(%q, %d) = %q, %v; want %q", tc.in, tc.port, got, err, tc.want)
		}
	}
}

func TestParseTargetAndRemoteIP(t *testing.T) {
	for in, want := range map[string]string{
		"127.0.0.1:5":         "127.0.0.1:5",
		"192.168.1.255":       "192.168.1.255:47474", // broadcast allowed for extra targets
		"255.255.255.255:9":   "255.255.255.255:9",
		" 10.0.0.1:47480 ":    "10.0.0.1:47480",
		"[::ffff:10.0.0.2]:3": "10.0.0.2:3",
	} {
		got, err := parseTargetAddr(in, protocol.DefaultPort)
		if err != nil || got.String() != want {
			t.Errorf("parseTargetAddr(%q) = %v, %v; want %s", in, got, err, want)
		}
	}
	for _, in := range []string{"", "host:5", "0.0.0.0:5", "::1", "1.2.3.4:0"} {
		if got, err := parseTargetAddr(in, protocol.DefaultPort); err == nil {
			t.Errorf("parseTargetAddr(%q) = %v, want error", in, got)
		}
	}

	for in, want := range map[string]string{
		"192.168.1.9":               "192.168.1.9",
		"192.168.1.9:5000":          "192.168.1.9",
		"[::ffff:192.168.1.9]:5000": "192.168.1.9",
		"::ffff:192.168.1.9":        "192.168.1.9",
		"[192.168.1.9]":             "192.168.1.9",
		" 127.0.0.1 ":               "127.0.0.1",
	} {
		if got, ok := parseRemoteIP(in); !ok || got.String() != want {
			t.Errorf("parseRemoteIP(%q) = %v, %v; want %s", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "fe80::1", "[2001:db8::1]:5", "0.0.0.0", "224.1.1.1", "host", "255.255.255.255"} {
		if got, ok := parseRemoteIP(in); ok {
			t.Errorf("parseRemoteIP(%q) = %v, want rejection", in, got)
		}
	}
}

func TestSanitizeText(t *testing.T) {
	tests := []struct{ in, want string }{
		{"Morgan's MacBook Pro", "Morgan's MacBook Pro"},
		{"  padded  ", "padded"},
		{"line\nbreak\r\ntab\there", "line break tab here"},
		{"many     spaces", "many spaces"},
		{"bell\u0007 nul\u0000", "bell nul"},
		{"\u202egnp.exe", "gnp.exe"},                         // right-to-left override removed
		{"zero\u200bwidth\ufeff", "zerowidth"},               // ZWSP and BOM removed
		{"family 👨\u200d👩\u200d👧", "family 👨\u200d👩\u200d👧"}, // ZWJ kept
		{"bad\xffutf8", "bad\ufffdutf8"},
		{"\u00a0nbsp\u2028sep\u2029", "nbsp sep"},
		{strings.Repeat("é", 100), strings.Repeat("é", protocol.MaxDeviceNameRunes)},
		{strings.Repeat("a", 63) + " b", strings.Repeat("a", 63)}, // no trailing space
		{" \t\n", ""},
	}
	for _, tc := range tests {
		if got := sanitizeName(tc.in); got != tc.want {
			t.Errorf("sanitizeName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSanitizeDevice(t *testing.T) {
	good := devInfo(testID(5), "Good", 47474)
	if got, err := sanitizeDevice(good); err != nil || got != good {
		t.Fatalf("sanitizeDevice(good) = %+v, %v", got, err)
	}
	odd := good
	odd.Platform, odd.Receive, odd.Kind, odd.Version = "plan9", "nobody", "Server", "1.0\n<b>"
	got, err := sanitizeDevice(odd)
	if err != nil {
		t.Fatal(err)
	}
	if got.Platform != protocol.PlatformOther || got.Receive != protocol.ReceiveEveryone || got.Kind != "server" || got.Version != "1.0 <b>" {
		t.Errorf("sanitizeDevice(odd) = %+v", got)
	}
	for name, mut := range map[string]func(d *protocol.DeviceInfo){
		"id":       func(d *protocol.DeviceInfo) { d.ID = strings.Repeat("g", 64) },
		"protocol": func(d *protocol.DeviceInfo) { d.Protocol = 0 },
		"port":     func(d *protocol.DeviceInfo) { d.Port = -1 },
		"name":     func(d *protocol.DeviceInfo) { d.Name = "\u200b" },
	} {
		d := good
		mut(&d)
		if _, err := sanitizeDevice(d); err == nil {
			t.Errorf("sanitizeDevice accepted bad %s", name)
		}
	}
}

func TestDirectedBroadcastAndHosts(t *testing.T) {
	for in, want := range map[string]string{
		"192.168.1.23/24": "192.168.1.255",
		"10.0.0.5/22":     "10.0.3.255",
		"172.16.5.4/30":   "172.16.5.7",
		"10.1.2.3/8":      "10.255.255.255",
	} {
		got, ok := directedBroadcast(netip.MustParsePrefix(in))
		if !ok || got.String() != want {
			t.Errorf("directedBroadcast(%s) = %v, %v; want %s", in, got, ok, want)
		}
	}
	for _, in := range []string{"10.0.0.1/31", "10.0.0.1/32"} {
		if _, ok := directedBroadcast(netip.MustParsePrefix(in)); ok {
			t.Errorf("directedBroadcast(%s) ok, want none", in)
		}
	}

	hosts := hostAddrs(netip.MustParsePrefix("192.168.7.9/29"))
	var got []string
	for _, h := range hosts {
		got = append(got, h.String())
	}
	if want := []string{"192.168.7.9", "192.168.7.10", "192.168.7.11", "192.168.7.12", "192.168.7.13", "192.168.7.14"}; !slices.Equal(got, want) {
		t.Errorf("hostAddrs = %v", got)
	}
	if n := len(hostAddrs(netip.MustParsePrefix("10.0.0.1/22"))); n != 1022 {
		t.Errorf("/22 has %d hosts", n)
	}

	for in, want := range map[string]bool{
		"192.168.1.5/24": true, "10.0.0.1/22": true, "172.31.0.1/30": true, "172.16.0.1/24": true,
		"10.0.0.1/21": false, "10.0.0.1/31": false, "100.64.0.1/24": false, "8.8.8.8/24": false,
		"172.32.0.1/24": false, "169.254.1.1/24": false,
	} {
		if got := scannable(netip.MustParsePrefix(in)); got != want {
			t.Errorf("scannable(%s) = %v", in, got)
		}
	}

	list := []ifaceAddrs{
		{ifi: net.Interface{Name: "a"}, prefixes: []netip.Prefix{netip.MustParsePrefix("192.168.5.2/30")}},
		{ifi: net.Interface{Name: "b"}, prefixes: []netip.Prefix{netip.MustParsePrefix("192.168.5.1/30")}}, // same subnet, other own IP
	}
	if got := scanHosts(list, 9); len(got) != 0 {
		t.Errorf("scanHosts = %v, want none (both hosts are ours)", got)
	}
}

func TestUsablePrefixesAndInterfaceFilter(t *testing.T) {
	addrs := []net.Addr{
		&net.IPNet{IP: net.ParseIP("192.168.1.23"), Mask: net.CIDRMask(24, 32)},
		&net.IPNet{IP: net.ParseIP("169.254.3.4"), Mask: net.CIDRMask(16, 32)},
		&net.IPNet{IP: net.ParseIP("100.101.102.103"), Mask: net.CIDRMask(32, 32)},
		&net.IPNet{IP: net.ParseIP("fe80::1"), Mask: net.CIDRMask(64, 128)},
		&net.IPNet{IP: net.ParseIP("10.0.0.7").To16(), Mask: net.CIDRMask(120, 128)},
		&net.IPAddr{IP: net.ParseIP("10.9.9.9")},
	}
	got := usablePrefixes(addrs, false)
	want := []netip.Prefix{netip.MustParsePrefix("192.168.1.23/24"), netip.MustParsePrefix("10.0.0.7/24")}
	if !slices.Equal(got, want) {
		t.Errorf("usablePrefixes = %v, want %v", got, want)
	}
	lo := usablePrefixes([]net.Addr{&net.IPNet{IP: net.ParseIP("127.0.0.1"), Mask: net.CIDRMask(8, 32)}}, true)
	if len(lo) != 1 {
		t.Errorf("loopback prefixes = %v", lo)
	}

	up := net.FlagUp | net.FlagRunning
	for _, tc := range []struct {
		name     string
		flags    net.Flags
		loopback bool
		want     bool
	}{
		{"en0", up | net.FlagBroadcast | net.FlagMulticast, false, true},
		{"bridge100", up | net.FlagBroadcast, false, true},
		{"Wi-Fi", up | net.FlagMulticast, false, true},
		{"en1", net.FlagUp, false, false},
		{"utun3", up | net.FlagMulticast, false, false},
		{"awdl0", up | net.FlagMulticast, false, false},
		{"llw0", up, false, false},
		{"ppp0", up, false, false},
		{"tun0", up | net.FlagPointToPoint, false, false},
		{"lo0", up | net.FlagLoopback | net.FlagMulticast, false, false},
		{"lo0", up | net.FlagLoopback | net.FlagMulticast, true, true},
	} {
		if got := interfaceUsable(net.Interface{Name: tc.name, Flags: tc.flags}, tc.loopback); got != tc.want {
			t.Errorf("interfaceUsable(%s, %v, loopback=%v) = %v", tc.name, tc.flags, tc.loopback, got)
		}
	}

	// LocalAddrs never returns loopback, link-local or IPv6 addresses.
	for _, a := range LocalAddrs() {
		ip := netip.MustParseAddr(a.IP)
		if !ip.Is4() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || a.Name == "" || a.Prefix < 1 || a.Prefix > 30 {
			t.Errorf("LocalAddrs returned %+v", a)
		}
	}
}

func TestConfirmOrdering(t *testing.T) {
	var p peerEntry
	t0 := time.Unix(1000, 0)
	exp := 20 * time.Second
	addrs := func() []string {
		var out []string
		for _, a := range p.addrs {
			out = append(out, a.addr)
		}
		return out
	}
	p.confirm("10.0.0.1:1", t0, true, exp)
	p.confirm("10.0.0.2:1", t0.Add(10*time.Millisecond), true, exp) // same round: no reorder
	if got := addrs(); !slices.Equal(got, []string{"10.0.0.1:1", "10.0.0.2:1"}) {
		t.Fatalf("same round: %v", got)
	}
	p.confirm("10.0.0.2:1", t0.Add(5*time.Second), true, exp) // next round, other path first
	if got := addrs(); !slices.Equal(got, []string{"10.0.0.2:1", "10.0.0.1:1"}) {
		t.Fatalf("most recent first: %v", got)
	}
	// A probe confirmation does not displace a live UDP address.
	p.confirm("10.9.9.9:1", t0.Add(7*time.Second), false, exp)
	if got := addrs(); !slices.Equal(got, []string{"10.0.0.2:1", "10.9.9.9:1", "10.0.0.1:1"}) {
		t.Fatalf("probe after udp: %v", got)
	}
	// Once UDP is stale it does.
	p.confirm("10.9.9.9:1", t0.Add(40*time.Second), false, exp)
	if got := addrs(); got[0] != "10.9.9.9:1" {
		t.Fatalf("probe after stale udp: %v", got)
	}
	// Capped at maxAddrs, deduplicated.
	for i := range 10 {
		p.confirm("10.1.0."+string(rune('0'+i))+":1", t0.Add(time.Duration(50+i*2)*time.Second), true, exp)
	}
	if got := addrs(); len(got) != maxAddrs || got[0] != "10.1.0.9:1" {
		t.Fatalf("cap: %v", got)
	}
}

func TestComparePeers(t *testing.T) {
	ps := []Peer{
		{Info: protocol.DeviceInfo{ID: testID(3), Name: "beta"}},
		{Info: protocol.DeviceInfo{ID: testID(2), Name: "Alpha"}},
		{Info: protocol.DeviceInfo{ID: testID(1), Name: "alpha"}},
		{Info: protocol.DeviceInfo{ID: testID(4), Name: "Gamma"}},
	}
	slices.SortFunc(ps, comparePeers)
	var ids []string
	for _, p := range ps {
		ids = append(ids, p.Info.ID)
	}
	if want := []string{testID(1), testID(2), testID(3), testID(4)}; !slices.Equal(ids, want) {
		t.Errorf("order = %v", ids)
	}
}

func TestTokenBucket(t *testing.T) {
	b := tokenBucket{rate: 2, burst: 2}
	now := time.Unix(0, 0)
	if !b.take(now) || !b.take(now) || b.take(now) {
		t.Fatal("burst not enforced")
	}
	if !b.take(now.Add(600 * time.Millisecond)) {
		t.Fatal("tokens not refilled")
	}
}
