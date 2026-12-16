// Package netaddr holds the address classes that the API gate (who may call
// the recorder) and egress (where the recorder may connect) share.
package netaddr

import (
	"net"
	"net/netip"
)

// cgnat is 100.64.0.0/10 (RFC 6598): carrier-grade NAT, also Tailscale.
var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// IsPrivate reports whether ip is on a local network: RFC 1918, IPv6 ULA
// (fc00::/7) or carrier-grade NAT. These count as private both for
// exposure = "lan" (spec §8.1) and for sources.allow_private (§8.2).
func IsPrivate(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsPrivate() || cgnat.Contains(ip)
}

// IsPublic reports whether ip is an address on the internet. With
// exposure = "lan", requests from there are refused (spec §8.1), and
// discovery doesn't announce the recorder there.
func IsPublic(ip netip.Addr) bool {
	return ip.IsGlobalUnicast() && !IsPrivate(ip)
}

// OnLink reports whether ip is in one of the networks the host is on itself
// (local, from LocalNetworks). Such an address is a neighbour even when it is
// public: with IPv6, each device at home has a global address in the home
// network's /64. Networks wider than a /64 (IPv6) or /16 (IPv4) don't count,
// as they would take in more than a home network.
func OnLink(ip netip.Addr, local []netip.Prefix) bool {
	ip = ip.Unmap()
	for _, p := range local {
		narrowest := 64
		if p.Addr().Is4() {
			narrowest = 16
		}
		if p.Bits() >= narrowest && p.Contains(ip) {
			return true
		}
	}
	return false
}

// LocalNetworks lists the networks of the host's interfaces.
func LocalNetworks() ([]netip.Prefix, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip, ok := netip.AddrFromSlice(n.IP)
		if !ok {
			continue
		}
		ones, _ := n.Mask.Size()
		ip = ip.Unmap()
		if ip.Is4() && ones > 32 {
			ones -= 96
		}
		if p, err := ip.Prefix(ones); err == nil {
			out = append(out, p)
		}
	}
	return out, nil
}
