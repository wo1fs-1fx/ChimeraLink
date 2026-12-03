package discovery

// Tests of our own "addrs" (docs/SPEC.md §2.2): the addresses are
// ranked before the cap of maxOwnAddrs (the default-route address first, then
// physical-looking interfaces, the others, bridges and virtual interfaces last),
// and multicast and broadcast copies leave only from listed addresses.

import (
	"fmt"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"chimeralink/internal/protocol"
)

func TestNameRank(t *testing.T) {
	for _, tc := range []struct {
		rank  int
		names []string
	}{
		{rankPhysical, []string{"en0", "en5", "eth0", "eth1", "enp3s0", "eno1", "ens33", "enx00e04c680001", "wlan0", "wlp0s20f3", "wl0"}},
		{rankVirtual, []string{"br-0a1b2c3d4e5f", "docker0", "virbr0", "cni0", "lxdbr0", "veth9a8b7c6", "vmnet8", "vboxnet0",
			"tap0", "tun0", "utun3", "zt7nnig26", "tailscale0", "wg0"}},
		{rankOther, []string{"bridge0", "br0", "bond0", "anpi0", "ap1", "lo0", "lo", "ham0", "e"}},
	} {
		for _, name := range tc.names {
			if got := nameRank(name); got != tc.rank {
				t.Errorf("nameRank(%q) = %d, want %d", name, got, tc.rank)
			}
		}
	}
}

// iface returns a broadcast- and multicast-capable interface with prefixes.
func iface(name string, prefixes ...string) ifaceAddrs {
	ia := ifaceAddrs{ifi: net.Interface{Name: name, Flags: net.FlagUp | net.FlagRunning | net.FlagBroadcast | net.FlagMulticast}}
	for _, p := range prefixes {
		ia.prefixes = append(ia.prefixes, netip.MustParsePrefix(p))
	}
	return ia
}

// TestOwnAddrsRanking: the default-route address first (wherever its interface
// sorts), then physical-looking interfaces, then the others, then bridges and
// virtual interfaces, each in interface-name order; loopback addresses last and
// always kept; an address on two interfaces takes its better rank.
func TestOwnAddrsRanking(t *testing.T) {
	lo := ifaceAddrs{ifi: net.Interface{Name: "lo", Flags: net.FlagUp | net.FlagRunning | net.FlagLoopback},
		prefixes: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/8")}}
	list := []ifaceAddrs{ // in listInterfaces order (by name)
		iface("br-0a1b2c3d4e5f", "172.18.0.1/16"),
		iface("bridge0", "192.168.2.1/24"),
		iface("docker0", "172.17.0.1/16"),
		iface("eno1", "10.0.0.5/24", "10.0.0.6/24"),
		iface("enp3s0", "192.168.1.42/24"),
		lo,
		iface("lxdbr0", "10.20.30.1/24"),
		iface("veth1234", "10.99.0.1/24"),
		iface("virbr0", "192.168.122.1/24"),
		iface("wlp0s20f3", "192.168.1.43/24"),
		iface("zt0", "10.147.17.5/24", "10.0.0.6/24"), // 10.0.0.6 also on eno1
	}
	physical := []string{"10.0.0.5", "10.0.0.6", "192.168.1.42", "192.168.1.43"}
	other := []string{"192.168.2.1"}
	virtual := []string{"172.18.0.1", "172.17.0.1", "10.20.30.1", "10.99.0.1", "192.168.122.1", "10.147.17.5"}
	join := func(parts ...[]string) []string { return slices.Concat(parts...) }
	without := func(s []string, v string) []string {
		return slices.DeleteFunc(slices.Clone(s), func(x string) bool { return x == v })
	}

	for _, tc := range []struct {
		name     string
		route    string
		loopback bool
		want     []string
	}{
		{"no default route", "", false, join(physical, other, virtual)},
		{"default route on Wi-Fi", "192.168.1.43", false, join([]string{"192.168.1.43"}, without(physical, "192.168.1.43"), other, virtual)},
		{"default route on a bridge", "192.168.122.1", true, join([]string{"192.168.122.1"}, physical, other, without(virtual, "192.168.122.1"), []string{"127.0.0.1"})},
		{"default route through a tunnel we don't list", "100.64.0.7", true, join(physical, other, virtual, []string{"127.0.0.1"})},
	} {
		var route netip.Addr
		if tc.route != "" {
			route = netip.MustParseAddr(tc.route)
		}
		if got := ownAddrs(list, tc.loopback, route); !slices.Equal(got, tc.want) {
			t.Errorf("%s:\n got %v\nwant %v", tc.name, got, tc.want)
		}
	}

	// The cap keeps the best-ranked addresses and the loopback addresses.
	var many []ifaceAddrs
	for i := range 40 {
		many = append(many, iface(fmt.Sprintf("br-%012x", i), fmt.Sprintf("172.%d.%d.1/20", 18+i/16, (i%16)*16)))
	}
	many = append(many, iface("bond0", "192.168.5.5/24"), iface("eth0", "192.168.1.42/24"), lo, iface("wlan0", "10.9.0.2/24"))
	got := ownAddrs(many, true, netip.MustParseAddr("192.168.5.5"))
	want := []string{"192.168.5.5", "192.168.1.42", "10.9.0.2"}
	for i := range maxOwnAddrs - 4 {
		want = append(want, fmt.Sprintf("172.%d.%d.1", 18+i/16, (i%16)*16))
	}
	want = append(want, "127.0.0.1")
	if !slices.Equal(got, want) {
		t.Fatalf("43 addresses:\n got %v\nwant %v", got, want)
	}
}

// copySource models the source address the kernel gives a copy sent to d (see
// sourcesListed): a multicast copy leaves from the interface's first address, a
// directed broadcast from the first address in its subnet of the first
// interface that has one, the limited broadcast from the default-route address.
func copySource(t *testing.T, list []ifaceAddrs, route netip.Addr, d dest) netip.Addr {
	t.Helper()
	switch {
	case d.kind == destMulticast:
		for _, ia := range list {
			if ia.ifi.Name == d.ifi.Name {
				return ia.prefixes[0].Addr()
			}
		}
	case d.addr.Addr() == limitedBroadcast:
		return route
	case d.kind == destBroadcast:
		for _, ia := range list {
			for _, p := range ia.prefixes {
				if b, ok := directedBroadcast(p); ok && b == d.addr.Addr() {
					return p.Addr()
				}
			}
		}
	}
	t.Fatalf("no source for %v", d)
	return netip.Addr{}
}

// TestCopiesLeaveFromListedAddresses is the sending side of TestOwnAddrsManyBridges: a
// Linux host with 33 Docker bridges, docker0, a virtual machine bridge and its
// LAN and Wi-Fi interfaces. Its "addrs" keep the default-route address and the
// physical interfaces, every multicast and broadcast copy it sends leaves from a
// listed address (so receivers accept it), and the LAN gets all of its copies.
func TestCopiesLeaveFromListedAddresses(t *testing.T) {
	var list []ifaceAddrs
	for i := range 33 {
		list = append(list, iface(fmt.Sprintf("br-%012x", i), fmt.Sprintf("172.%d.%d.1/20", 18+i/16, (i%16)*16)))
	}
	list = append(list,
		// The first addresses of docker0 and virbr0 rank out of the list; their
		// second ones are the default-route address in two of the cases (contrived
		// setups, to check the per-address rules): virbr0's in the same subnet as
		// its first one, docker0's in another subnet.
		iface("docker0", "172.17.0.1/16", "192.168.50.2/24"),
		iface("enp3s0", "192.168.1.42/24", "192.168.1.77/24", "10.10.0.4/24"),
		iface("virbr0", "192.168.122.1/24", "192.168.122.9/24"),
		iface("wlp0s20f3", "10.1.1.5/24"),
	)
	for _, tc := range []struct {
		name    string
		route   string
		limited bool // 255.255.255.255 is sent
	}{
		{name: "default route on the LAN", route: "192.168.1.42", limited: true},
		{name: "default route on docker0's second address", route: "192.168.50.2", limited: true},
		{name: "default route on virbr0's second address", route: "192.168.122.9", limited: true},
		{name: "no default route", route: ""},
		{name: "default route through a tunnel", route: "100.64.0.7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			self := newSelf(t, "ubuntu", 47474)
			s := New(Options{Self: self.get, Signer: self.priv, Logf: newLogSink(t).logf})
			t.Cleanup(func() { _ = s.Close() })
			var route netip.Addr
			if tc.route != "" {
				route = netip.MustParseAddr(tc.route)
			}
			s.listIfaces = func() []ifaceAddrs { return list }
			s.defaultRoute = func() netip.Addr { return route }
			s.rescan(time.Now())

			addrs := s.addrs()
			if len(addrs) != maxOwnAddrs {
				t.Fatalf("%d addresses: %v", len(addrs), addrs)
			}
			if tc.limited && addrs[0] != tc.route { // the cases whose default route we list
				t.Fatalf("the default-route address is not first: %v", addrs)
			}
			for _, a := range []string{"192.168.1.42", "192.168.1.77", "10.10.0.4", "10.1.1.5"} {
				if !slices.Contains(addrs, a) {
					t.Fatalf("physical address %s not listed: %v", a, addrs)
				}
			}
			var mc, bc []string
			limited := false
			for _, d := range s.destinations() {
				src := copySource(t, list, route, d)
				if !slices.Contains(addrs, src.String()) {
					t.Errorf("a copy to %v leaves from %v, which is not in addrs %v", d, src, addrs)
				}
				switch {
				case d.kind == destMulticast:
					mc = append(mc, d.ifi.Name)
				case d.addr.Addr() == limitedBroadcast:
					limited = true
				default:
					bc = append(bc, d.addr.Addr().String())
				}
			}
			if limited != tc.limited {
				t.Errorf("limited broadcast sent = %v, want %v", limited, tc.limited)
			}
			// The LAN and Wi-Fi interfaces get every copy, once per subnet.
			for _, name := range []string{"enp3s0", "wlp0s20f3"} {
				if !slices.Contains(mc, name) {
					t.Errorf("no multicast out of %s: %v", name, mc)
				}
			}
			for _, b := range []string{"192.168.1.255", "10.10.0.255", "10.1.1.255"} {
				if !slices.Contains(bc, b) {
					t.Errorf("no directed broadcast to %s: %v", b, bc)
				}
			}
			if slices.Contains(mc, "docker0") || slices.Contains(bc, "172.17.255.255") {
				t.Errorf("copies through docker0 from its unlisted first address: multicast %v, broadcast %v", mc, bc)
			}
			if slices.Contains(mc, "virbr0") || slices.Contains(bc, "192.168.122.255") {
				t.Errorf("copies through virbr0 from its unlisted first address: multicast %v, broadcast %v", mc, bc)
			}
			if tc.route == "192.168.50.2" && !slices.Contains(bc, "192.168.50.255") {
				t.Errorf("no directed broadcast from the listed default-route address: %v", bc)
			}
			if st := s.Stats(); slices.Contains(st.Interfaces, "br-000000000020") || !slices.Contains(st.Interfaces, "enp3s0") {
				t.Errorf("interfaces used: %v", st.Interfaces)
			}
		})
	}
}

// TestDefaultRouteAddr: the real lookup sends nothing and finds one of this
// machine's own addresses (or nothing, without a default route or where the
// sandbox forbids it).
func TestDefaultRouteAddr(t *testing.T) {
	if testing.Short() {
		t.Skip("looks at the real routing table")
	}
	a := defaultRouteAddr()
	if !a.IsValid() {
		t.Skip("no IPv4 default route here")
	}
	if !a.Is4() {
		t.Fatalf("default-route address %v is not IPv4", a)
	}
	local, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, la := range local {
		if ipn, ok := la.(*net.IPNet); ok {
			if ip, ok := netip.AddrFromSlice(ipn.IP); ok && ip.Unmap() == a {
				t.Logf("default-route address: %v", a)
				return
			}
		}
	}
	t.Fatalf("default-route address %v is not one of this machine's addresses %v", a, local)
}

// TestOwnAddrsManyBridges: a Linux host with 32 running Docker bridges (br-*, which
// sort before the LAN interface) still lists its LAN address in "addrs"; without it a
// LAN receiver would drop all of its datagrams (source IP not listed) and never show
// it. (No default-route address here; ownAddrs would put that first.)
func TestOwnAddrsManyBridges(t *testing.T) {
	up := net.FlagUp | net.FlagRunning | net.FlagBroadcast | net.FlagMulticast
	var list []ifaceAddrs
	for i := 0; i < 32; i++ {
		list = append(list, ifaceAddrs{ifi: net.Interface{Name: fmt.Sprintf("br-%012x", i), Flags: up},
			prefixes: []netip.Prefix{netip.MustParsePrefix(fmt.Sprintf("172.%d.%d.1/20", 18+i/16, (i%16)*16))}})
	}
	list = append(list, ifaceAddrs{ifi: net.Interface{Name: "wlp0s20f3", Flags: up},
		prefixes: []netip.Prefix{netip.MustParsePrefix("192.168.1.42/24")}})
	addrs := ownAddrs(list, false, netip.Addr{})
	t.Logf("sender addrs: %d entries; LAN address 192.168.1.42 included: %v", len(addrs), slices.Contains(addrs, "192.168.1.42"))

	// The LAN receiver gets the sender's multicast/broadcast copy from 192.168.1.42.
	self := newSelf(t, "Me", 50399)
	s := New(Options{Self: self.get, Signer: self.priv, Logf: newLogSink(t).logf})
	defer s.Close()
	linux := newTestPeer(t, "ubuntu", 47474, addrs...)
	s.handleDatagram(linux.datagram(t, protocol.AnnounceHello, true), netip.MustParseAddrPort("192.168.1.42:47474"), time.Now())
	received, invalid, _ := counters(s)
	_, listed := entry(s, linux.id)
	t.Logf("receiver: received=%d invalid=%d listed=%v", received, invalid, listed)
	if !listed {
		t.Errorf("a host with 33 interface addresses is invisible over UDP to LAN peers")
	}
}
