package discovery

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"

	"chimeralink/internal/protocol"
)

// maxAddrInputLen bounds user-supplied address strings.
const maxAddrInputLen = 300

// errNeedsResolve is returned by normalizeAddr(…, resolve=false) for hostnames.
var errNeedsResolve = errors.New("hostname must be resolved")

// NormalizeAddr turns "ip", "ip:port", "host" or "host:port" into "ip:port" (IPv4),
// using defaultPort when no port is given (protocol.DefaultPort if defaultPort is
// not a valid port). Hostnames are resolved with a 3 s timeout. IPv6 addresses,
// port 0 and addresses that cannot belong to a device (0.0.0.0, multicast,
// 255.255.255.255) are rejected.
func NormalizeAddr(addr string, defaultPort int) (string, error) {
	return normalizeAddr(context.Background(), addr, defaultPort, true)
}

// normalizeAddr implements NormalizeAddr; without resolve, hostnames yield
// errNeedsResolve instead of a DNS lookup.
func normalizeAddr(ctx context.Context, addr string, defaultPort int, resolve bool) (string, error) {
	host, port, err := splitAddr(addr, defaultPort)
	if err != nil {
		return "", err
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip, err = checkPeerIP(ip); err != nil {
			return "", err
		}
		return netip.AddrPortFrom(ip, port).String(), nil
	}
	if err := checkHostname(host); err != nil {
		return "", err
	}
	if !resolve {
		return "", errNeedsResolve
	}
	ip, err := resolveIPv4(ctx, host)
	if err != nil {
		return "", err
	}
	return netip.AddrPortFrom(ip, port).String(), nil
}

// splitAddr separates host and port, applying the default port.
func splitAddr(addr string, defaultPort int) (string, uint16, error) {
	a := strings.TrimSpace(addr)
	switch {
	case a == "":
		return "", 0, errors.New("address is empty")
	case len(a) > maxAddrInputLen:
		return "", 0, errors.New("address is too long")
	}
	if defaultPort < 1 || defaultPort > 65535 {
		defaultPort = protocol.DefaultPort
	}
	// Bare IP literals first: IPv6 literals contain colons and must not be split.
	if _, err := netip.ParseAddr(a); err == nil {
		return a, uint16(defaultPort), nil
	}
	if strings.HasPrefix(a, "[") && strings.HasSuffix(a, "]") {
		inner := a[1 : len(a)-1]
		if _, err := netip.ParseAddr(inner); err != nil {
			return "", 0, fmt.Errorf("invalid address %q", a)
		}
		return inner, uint16(defaultPort), nil
	}
	host, portStr, err := net.SplitHostPort(a)
	if err != nil {
		if strings.ContainsAny(a, ":[]") {
			return "", 0, fmt.Errorf("invalid address %q", a)
		}
		return a, uint16(defaultPort), nil
	}
	if host == "" {
		return "", 0, fmt.Errorf("invalid address %q: missing host", a)
	}
	port, err := parsePort(portStr)
	if err != nil {
		return "", 0, fmt.Errorf("invalid address %q: %w", a, err)
	}
	return host, port, nil
}

// parsePort accepts decimal ports 1..65535.
func parsePort(s string) (uint16, error) {
	if s == "" || len(s) > 5 || strings.Trim(s, "0123456789") != "" {
		return 0, fmt.Errorf("invalid port %q", s)
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("invalid port %q (must be 1-65535)", s)
	}
	return uint16(n), nil
}

// checkPeerIP accepts IPv4 (or IPv4-mapped IPv6) unicast addresses.
func checkPeerIP(ip netip.Addr) (netip.Addr, error) {
	if ip.Zone() == "" {
		ip = ip.Unmap()
	}
	switch {
	case !ip.Is4():
		return netip.Addr{}, errors.New("IPv6 addresses are not supported, use the device's IPv4 address")
	case ip.IsUnspecified(), ip.IsMulticast(), ip == limitedBroadcast:
		return netip.Addr{}, fmt.Errorf("%s is not a device address", ip)
	}
	return ip, nil
}

// checkHostname validates a DNS name (ASCII letters, digits, '-', '_' and dots).
// Names made only of digits and dots are malformed IPv4 addresses, not hostnames.
func checkHostname(h string) error {
	name := strings.TrimSuffix(h, ".")
	if name == "" || len(name) > 253 {
		return fmt.Errorf("invalid address %q", h)
	}
	numeric := true
	for label := range strings.SplitSeq(name, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return fmt.Errorf("invalid address %q", h)
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			switch {
			case c >= '0' && c <= '9':
			case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '-', c == '_':
				numeric = false
			default:
				return fmt.Errorf("invalid address %q", h)
			}
		}
	}
	if numeric {
		return fmt.Errorf("invalid IPv4 address %q", h)
	}
	return nil
}

// resolveIPv4 looks up host (3 s timeout) and returns its first usable IPv4 address.
func resolveIPv4(ctx context.Context, host string) (netip.Addr, error) {
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("cannot resolve %q: %w", host, err)
	}
	for _, ip := range ips {
		if ip, err := checkPeerIP(ip); err == nil {
			return ip, nil
		}
	}
	return netip.Addr{}, fmt.Errorf("%q has no usable IPv4 address", host)
}

// parseTargetAddr parses an ExtraTargets entry: a literal IPv4 address with an
// optional port. Broadcast addresses are allowed here (deliberate configuration).
func parseTargetAddr(addr string, defaultPort int) (netip.AddrPort, error) {
	host, port, err := splitAddr(addr, defaultPort)
	if err != nil {
		return netip.AddrPort{}, err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("not an IPv4 address: %q", host)
	}
	if ip.Zone() == "" {
		ip = ip.Unmap()
	}
	if !ip.Is4() || ip.IsUnspecified() {
		return netip.AddrPort{}, fmt.Errorf("not a usable IPv4 address: %q", host)
	}
	return netip.AddrPortFrom(ip, port), nil
}

// parseRemoteIP parses the remote IP given to Learn: "ip", "ip:port" or
// "[ip]:port", IPv4 or IPv4-mapped IPv6.
func parseRemoteIP(s string) (netip.Addr, bool) {
	s = strings.TrimSpace(s)
	var ip netip.Addr
	if ap, err := netip.ParseAddrPort(s); err == nil {
		ip = ap.Addr()
	} else if a, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(s, "["), "]")); err == nil {
		ip = a
	} else {
		return netip.Addr{}, false
	}
	ip, err := checkPeerIP(ip)
	return ip, err == nil
}

// addrString formats ip:port.
func addrString(ip netip.Addr, port int) string {
	return netip.AddrPortFrom(ip, uint16(port)).String()
}
