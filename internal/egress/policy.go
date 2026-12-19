// Package egress is the recorder's only way out (spec §8.2, decisions 3, 11,
// 24 and 42): an HTTP client, and a proxy through which ffmpeg reaches the
// sources. Both dial with one policy that checks every address they connect
// to, after DNS and for every redirect, so a playlist can't point the
// recorder at itself, the host's loopback services or a cloud metadata
// endpoint.
package egress

import (
	"fmt"
	"net/netip"
	"slices"

	"github.com/ralph/fibre-recorder/internal/netaddr"
)

// class is what an address is, for the policy.
type class int

const (
	public  class = iota
	private       // netaddr.IsPrivate: allowed unless allow_private is off
	blocked       // never: loopback, link-local, multicast, reserved, unspecified
)

type rangeRule struct {
	prefix netip.Prefix
	class  class
	why    string
}

func rule(p string, c class, why string) rangeRule {
	return rangeRule{netip.MustParsePrefix(p), c, why}
}

// rules classify what isn't private; the first match wins. IPv4 not listed
// is public; IPv6 not listed is blocked (only 2000::/3 is global unicast).
// One table rather than netip's Is* methods, so the policy reads in one place.
var rules = []rangeRule{
	rule("0.0.0.0/8", blocked, "unspecified or this-network"),
	rule("127.0.0.0/8", blocked, "loopback"),
	rule("169.254.0.0/16", blocked, "link-local (and cloud metadata)"),
	rule("192.0.0.0/24", blocked, "reserved"),
	rule("192.88.99.0/24", blocked, "reserved"),
	rule("198.18.0.0/15", blocked, "reserved"),
	rule("224.0.0.0/4", blocked, "multicast"),
	rule("240.0.0.0/4", blocked, "reserved or broadcast"),
	rule("0.0.0.0/0", public, ""),
	rule("::1/128", blocked, "loopback"),
	rule("::/128", blocked, "unspecified"),
	rule("fe80::/10", blocked, "link-local"),
	rule("ff00::/8", blocked, "multicast"),
	rule("2001::/23", blocked, "reserved"), // Teredo and other protocol assignments
	rule("2000::/3", public, ""),
	rule("::/0", blocked, "reserved"),
}

// Embedded IPv4: NAT64 and 6to4 reach an IPv4 address, which decides.
var (
	nat64  = netip.MustParsePrefix("64:ff9b::/96")
	sixTo4 = netip.MustParsePrefix("2002::/16")
)

// effective is the address that decides: unmapped, without a zone (a prefix
// never contains a zoned address), and for NAT64 and 6to4 the IPv4 inside.
func effective(ip netip.Addr) netip.Addr {
	ip = ip.Unmap().WithZone("")
	b := ip.As16()
	switch {
	case ip.Is6() && nat64.Contains(ip):
		return netip.AddrFrom4([4]byte(b[12:16]))
	case ip.Is6() && sixTo4.Contains(ip):
		return netip.AddrFrom4([4]byte(b[2:6]))
	}
	return ip
}

// metadata are cloud metadata endpoints inside ranges that are otherwise
// private (the link-local ones, 169.254.169.254 and fe80::, are blocked anyway).
var metadata = []netip.Addr{
	netip.MustParseAddr("fd00:ec2::254"),   // AWS, IPv6
	netip.MustParseAddr("100.100.100.200"), // Alibaba Cloud
}

func classify(ip netip.Addr) (class, string) {
	ip = effective(ip)
	if slices.Contains(metadata, ip) {
		return blocked, "cloud metadata"
	}
	if netaddr.IsPrivate(ip) { // overlaps none of the blocked ranges
		return private, ""
	}
	for _, r := range rules {
		if r.prefix.Contains(ip) {
			return r.class, r.why
		}
	}
	return blocked, "not an IP address" // the rules cover every valid address
}

// BlockedError is a refused destination. It names the address and the
// reason, never the URL (which may carry credentials).
type BlockedError struct {
	Addr   netip.Addr
	Reason string
}

func (e *BlockedError) Error() string {
	return fmt.Sprintf("address %s is not allowed: %s", e.Addr, e.Reason)
}

// check decides whether ip may be connected to. own holds the recorder's
// own addresses, unmapped.
func check(ip netip.Addr, allowPrivate bool, own []netip.Addr) error {
	ip = ip.Unmap().WithZone("")
	c, why := classify(ip)
	switch {
	case c == blocked:
		return &BlockedError{ip, why}
	case c == private && !allowPrivate:
		return &BlockedError{ip, "private address, and sources.allow_private is off"}
	case slices.Contains(own, ip) || slices.Contains(own, effective(ip)):
		return &BlockedError{ip, "one of the recorder's own addresses"}
	}
	return nil
}
