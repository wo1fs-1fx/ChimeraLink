package discovery

import (
	"encoding/binary"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

// ifaceAddrs is a suitable interface with its usable IPv4 prefixes.
type ifaceAddrs struct {
	ifi      net.Interface
	prefixes []netip.Prefix
}

// signature identifies the interface state a multicast membership was made with.
func (ia ifaceAddrs) signature() string {
	var b strings.Builder
	b.WriteString(ia.ifi.Name)
	b.WriteByte('|')
	b.WriteString(strconv.FormatUint(uint64(ia.ifi.Flags), 16))
	for _, p := range ia.prefixes {
		b.WriteByte('|')
		b.WriteString(p.String())
	}
	return b.String()
}

// skippedNamePrefixes are interfaces that never lead to LAN peers: Apple Wireless
// Direct Link / low-latency WLAN, tunnels (VPN, IPsec, PPP, 6to4, gif).
var skippedNamePrefixes = []string{"awdl", "llw", "utun", "ipsec", "ppp", "gif", "stf"}

// Interface name classes, used to rank our own addresses (ownAddrs).
var (
	// physicalNamePrefixes look like network cards: en* (macOS en0, Linux enp*,
	// eno*, ens*, enx*), eth*, wl* (wlan*, wlp*).
	physicalNamePrefixes = []string{"en", "eth", "wl"}
	// virtualNamePrefixes are bridges, virtual Ethernet pairs, virtual machine
	// networks, tunnels and overlay networks (Docker user networks are br-<id>).
	virtualNamePrefixes = []string{"br-", "docker", "virbr", "cni", "lxdbr", "veth", "vmnet", "vboxnet",
		"tap", "tun", "utun", "zt", "tailscale", "wg"}
)

// Ranks of our own addresses, best first (ownAddrs).
const (
	rankRoute    = iota // the address the kernel uses for the IPv4 default route
	rankPhysical        // an interface with a physical-looking name
	rankOther           // any other interface
	rankVirtual         // a bridge or virtual interface
)

// nameRank returns the rank of the addresses of the interface called name.
func nameRank(name string) int {
	for _, p := range physicalNamePrefixes {
		if strings.HasPrefix(name, p) {
			return rankPhysical
		}
	}
	for _, p := range virtualNamePrefixes {
		if strings.HasPrefix(name, p) {
			return rankVirtual
		}
	}
	return rankOther
}

// routeProbeAddr is where defaultRouteAddr points a UDP socket: 192.0.2.1
// (TEST-NET-1, RFC 5737, used by no host) and the discard port.
var routeProbeAddr = &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 9}

// defaultRouteAddr returns the IPv4 address the kernel uses as the source for
// destinations behind the default route (the zero Addr when there is no default
// route). It connects a UDP socket to routeProbeAddr and reads the socket's
// local address: connecting a UDP socket only selects a route and a source
// address, so nothing is sent.
func defaultRouteAddr() netip.Addr {
	c, err := net.DialUDP("udp4", nil, routeProbeAddr)
	if err != nil {
		return netip.Addr{}
	}
	defer c.Close()
	la, ok := c.LocalAddr().(*net.UDPAddr)
	if !ok {
		return netip.Addr{}
	}
	a := la.AddrPort().Addr().Unmap()
	if !a.Is4() || a.IsUnspecified() {
		return netip.Addr{}
	}
	return a
}

// listInterfaces returns the up and running, non point-to-point interfaces (loopback
// only when loopback is set) that have at least one usable IPv4 address, sorted by
// name.
func listInterfaces(loopback bool) []ifaceAddrs {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []ifaceAddrs
	for _, ifi := range ifs {
		if !interfaceUsable(ifi, loopback) {
			continue
		}
		addrs, err := ifi.Addrs()
		if err != nil {
			continue
		}
		if pfx := usablePrefixes(addrs, ifi.Flags&net.FlagLoopback != 0); len(pfx) > 0 {
			out = append(out, ifaceAddrs{ifi: ifi, prefixes: pfx})
		}
	}
	slices.SortStableFunc(out, func(a, b ifaceAddrs) int { return strings.Compare(a.ifi.Name, b.ifi.Name) })
	return out
}

// interfaceUsable applies the flag and name filters.
func interfaceUsable(ifi net.Interface, loopback bool) bool {
	f := ifi.Flags
	switch {
	case f&net.FlagUp == 0, f&net.FlagRunning == 0, f&net.FlagPointToPoint != 0:
		return false
	case f&net.FlagLoopback != 0:
		return loopback
	}
	for _, p := range skippedNamePrefixes {
		if strings.HasPrefix(ifi.Name, p) {
			return false
		}
	}
	return true
}

// usablePrefixes extracts the IPv4 prefixes worth announcing on: no link-local
// (169.254/16) addresses, and no /31 or /32 host routes (VPN-style addresses that
// cannot have LAN neighbours), except on loopback interfaces.
func usablePrefixes(addrs []net.Addr, loopbackIf bool) []netip.Prefix {
	var out []netip.Prefix
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip, ok := netip.AddrFromSlice(ipn.IP)
		if !ok {
			continue
		}
		ip = ip.Unmap()
		if !ip.Is4() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsMulticast() {
			continue
		}
		if ip.IsLoopback() != loopbackIf {
			continue
		}
		ones, bits := ipn.Mask.Size()
		switch {
		case bits == 32:
		case bits == 128 && ones >= 96:
			ones -= 96
		default:
			continue
		}
		if ones > 30 && !loopbackIf {
			continue
		}
		p := netip.PrefixFrom(ip, ones)
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// directedBroadcast returns the broadcast address (ip | ^mask) of an IPv4 subnet of
// at most /30.
func directedBroadcast(p netip.Prefix) (netip.Addr, bool) {
	if !p.Addr().Is4() || p.Bits() < 1 || p.Bits() > 30 {
		return netip.Addr{}, false
	}
	a := p.Addr().As4()
	v := binary.BigEndian.Uint32(a[:]) | ^(^uint32(0) << (32 - p.Bits()))
	binary.BigEndian.PutUint32(a[:], v)
	return netip.AddrFrom4(a), true
}

// LocalAddrs returns the up, non-loopback IPv4 addresses of this machine (skipping
// point-to-point/VPN tunnels and link-local 169.254/16), sorted by interface name.
// Within an interface the operating system's order is kept (primary first).
// Broadcast is empty for interfaces without broadcast support.
func LocalAddrs() []InterfaceAddr {
	out := []InterfaceAddr{}
	for _, ia := range listInterfaces(false) {
		for _, p := range ia.prefixes {
			e := InterfaceAddr{Name: ia.ifi.Name, IP: p.Addr().String(), Prefix: p.Bits()}
			if ia.ifi.Flags&net.FlagBroadcast != 0 {
				if b, ok := directedBroadcast(p); ok {
					e.Broadcast = b.String()
				}
			}
			out = append(out, e)
		}
	}
	return out
}
