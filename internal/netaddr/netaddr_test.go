package netaddr

import (
	"net/netip"
	"slices"
	"testing"
)

func TestIsPrivate(t *testing.T) {
	cases := map[string]bool{
		"10.1.2.3": true, "172.16.0.1": true, "172.31.255.255": true, "192.168.1.10": true,
		"100.64.0.1": true, "100.127.255.255": true, "fd12::5": true, "::ffff:192.168.1.10": true,
		"172.32.0.1": false, "100.128.0.1": false, "203.0.113.10": false, "2001:db8::1": false, "127.0.0.1": false,
	}
	for in, want := range cases {
		if got := IsPrivate(netip.MustParseAddr(in)); got != want {
			t.Errorf("IsPrivate(%s) = %v, want %v", in, got, want)
		}
	}
}

func TestIsPublic(t *testing.T) {
	for in, want := range map[string]bool{
		"203.0.113.10": true, "2001:db8::1": true,
		"192.168.1.10": false, "100.64.0.1": false, "fd12::5": false, "127.0.0.1": false, "::1": false, "169.254.1.2": false, "fe80::1": false,
	} {
		if got := IsPublic(netip.MustParseAddr(in)); got != want {
			t.Errorf("IsPublic(%s) = %v, want %v", in, got, want)
		}
	}
}

func TestOnLink(t *testing.T) {
	local := []netip.Prefix{
		netip.MustParsePrefix("2001:db8:1:2::/64"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("2001:db8::/32"),       // not a /64: not a home network
		netip.MustParsePrefix("2001:db8:9:9::5/128"), // the same
	}
	for in, want := range map[string]bool{
		"2001:db8:1:2::9": true,
		"2001:db8:1:3::9": false, "2001:db8:7::1": false, "2001:db8:9:9::5": false,
		"203.0.113.77": false, "::ffff:203.0.113.77": false, // IPv4 never
	} {
		if got := OnLink(netip.MustParseAddr(in), local); got != want {
			t.Errorf("OnLink(%s) = %v, want %v", in, got, want)
		}
	}
}

func TestLocalNetworks(t *testing.T) {
	local, err := LocalNetworks()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(local, netip.MustParsePrefix("127.0.0.0/8")) {
		t.Errorf("loopback's network isn't among %v", local)
	}
}
