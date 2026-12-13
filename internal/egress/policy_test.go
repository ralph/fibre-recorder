package egress

import (
	"errors"
	"net/netip"
	"testing"
)

func TestClassify(t *testing.T) {
	cases := map[string]class{
		// public
		"203.0.113.10": public, "2001:db8::10": public, "64:ff9b::cb00:710a": public, "2002:cb00:710a::1": public,
		// private
		"10.1.2.3": private, "172.16.0.1": private, "172.31.255.255": private, "192.168.1.10": private,
		"100.101.102.103": private, "fd12::5": private, "::ffff:192.168.1.10": private,
		// blocked
		"127.0.0.1": blocked, "127.1.2.3": blocked, "::1": blocked, "::ffff:127.0.0.1": blocked,
		"0.0.0.0": blocked, "::": blocked, "169.254.169.254": blocked, "fe80::1": blocked,
		"224.0.0.251": blocked, "ff02::fb": blocked, "255.255.255.255": blocked, "240.0.0.1": blocked,
		"198.18.0.1": blocked, "192.0.0.170": blocked, "2001::1": blocked, "fec0::1": blocked, "100::1": blocked,
		"::127.0.0.1": blocked, "64:ff9b::7f00:1": blocked, "64:ff9b::a9fe:a9fe": blocked, "2002:7f00:1::1": blocked,
		"64:ff9b::c0a8:10a": private, "fe80::1%eth0": blocked, "fd00:ec2::254": blocked, "100.100.100.200": blocked, "fd12::5%eth0": private,
	}
	for in, want := range cases {
		if got, _ := classify(netip.MustParseAddr(in)); got != want {
			t.Errorf("classify(%s) = %d, want %d", in, got, want)
		}
	}
}

func TestCheck(t *testing.T) {
	own := []netip.Addr{netip.MustParseAddr("192.168.1.20"), netip.MustParseAddr("2001:db8::20")} // unmapped, as interfaceAddrs gives them
	cases := []struct {
		ip           string
		allowPrivate bool
		ok           bool
	}{
		{"203.0.113.10", true, true},
		{"203.0.113.10", false, true},
		{"192.168.1.10", true, true},
		{"192.168.1.10", false, false},
		{"fd12::5", false, false},
		{"192.168.1.20", true, false},        // own
		{"::ffff:192.168.1.20", true, false}, // own, mapped
		{"2001:db8::20", true, false},        // own, public
		{"127.0.0.1", true, false},
		{"64:ff9b::c0a8:114", true, false}, // own, through NAT64
		{"2002:c0a8:114::1", true, false},  // own, through 6to4
	}
	for _, c := range cases {
		err := check(netip.MustParseAddr(c.ip), c.allowPrivate, own)
		var be *BlockedError
		if (err == nil) != c.ok || (err != nil && !errors.As(err, &be)) {
			t.Errorf("check(%s, allowPrivate=%v) = %v, want ok=%v", c.ip, c.allowPrivate, err, c.ok)
		}
	}
}

func TestClassifyNeverPanics(t *testing.T) {
	if c, _ := classify(netip.Addr{}); c != blocked {
		t.Errorf("zero address: %d, want blocked", c)
	}
}
