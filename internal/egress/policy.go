// Package egress is the recorder's only outbound HTTP client (spec §8.2,
// decisions 3, 11 and 24). Its dialer checks every address it connects to,
// after DNS and for every redirect, so a playlist can't point the recorder at
// itself, the host's loopback services or a cloud metadata endpoint.
package egress

import (
	"fmt"
	"net/netip"
)

// class is what an address is, for the policy.
type class int

const (
	public  class = iota
	private       // RFC 1918, CGNAT (Tailscale), IPv6 ULA: allowed unless allow_private is off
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

// v4Rules and v6Rules classify addresses; the first match wins. IPv4 not
// listed is public. IPv6 outside 2000::/3 and fc00::/7 is blocked.
var v4Rules = []rangeRule{
	rule("0.0.0.0/8", blocked, "unspecified or this-network"),
	rule("127.0.0.0/8", blocked, "loopback"),
	rule("169.254.0.0/16", blocked, "link-local (and cloud metadata)"),
	rule("192.0.0.0/24", blocked, "reserved"),
	rule("192.88.99.0/24", blocked, "reserved"),
	rule("198.18.0.0/15", blocked, "reserved"),
	rule("224.0.0.0/4", blocked, "multicast"),
	rule("240.0.0.0/4", blocked, "reserved or broadcast"),
	rule("10.0.0.0/8", private, ""),
	rule("172.16.0.0/12", private, ""),
	rule("192.168.0.0/16", private, ""),
	rule("100.64.0.0/10", private, ""),
}

var v6Rules = []rangeRule{
	rule("::1/128", blocked, "loopback"),
	rule("::/128", blocked, "unspecified"),
	rule("fe80::/10", blocked, "link-local"),
	rule("ff00::/8", blocked, "multicast"),
	rule("fc00::/7", private, ""),
	rule("2001::/23", blocked, "reserved"), // Teredo and other protocol assignments
	rule("2000::/3", public, ""),
}

// Embedded IPv4: NAT64 and 6to4 reach an IPv4 address, which decides.
var (
	nat64  = netip.MustParsePrefix("64:ff9b::/96")
	sixTo4 = netip.MustParsePrefix("2002::/16")
)

func classify(ip netip.Addr) (class, string) {
	ip = ip.Unmap()
	if ip.Is4() {
		for _, r := range v4Rules {
			if r.prefix.Contains(ip) {
				return r.class, r.why
			}
		}
		return public, ""
	}
	b := ip.As16()
	switch {
	case nat64.Contains(ip):
		return classify(netip.AddrFrom4([4]byte(b[12:16])))
	case sixTo4.Contains(ip):
		return classify(netip.AddrFrom4([4]byte(b[2:6])))
	}
	for _, r := range v6Rules {
		if r.prefix.Contains(ip) {
			return r.class, r.why
		}
	}
	return blocked, "reserved"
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

// check decides whether ip may be connected to.
func check(ip netip.Addr, allowPrivate bool, own []netip.Addr) error {
	ip = ip.Unmap()
	c, why := classify(ip)
	switch {
	case c == blocked:
		return &BlockedError{ip, why}
	case c == private && !allowPrivate:
		return &BlockedError{ip, "private address, and sources.allow_private is off"}
	}
	for _, o := range own {
		if o.Unmap() == ip {
			return &BlockedError{ip, "one of the recorder's own addresses"}
		}
	}
	return nil
}
