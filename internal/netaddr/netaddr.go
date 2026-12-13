// Package netaddr holds the address classes that the API gate (who may call
// the recorder) and egress (where the recorder may connect) share.
package netaddr

import "net/netip"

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
