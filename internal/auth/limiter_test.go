package auth

import (
	"net/netip"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/clock"
)

func TestLimiterBlocksAndForgives(t *testing.T) {
	clk := clock.NewFake(t0)
	l := NewLimiter(clk)
	ip := netip.MustParseAddr("192.168.1.20")
	other := netip.MustParseAddr("192.168.1.21")
	for range MaxFailures - 1 {
		l.Fail(ip)
		clk.Advance(time.Minute)
	}
	if _, blocked := l.Blocked(ip); blocked {
		t.Fatal("blocked before the limit")
	}
	l.Fail(ip)
	wait, blocked := l.Blocked(ip)
	if !blocked || wait != FailureWindow-time.Duration(MaxFailures-1)*time.Minute {
		t.Fatalf("at the limit: blocked %v, wait %v", blocked, wait)
	}
	if _, blocked := l.Blocked(other); blocked {
		t.Error("another address is blocked")
	}
	clk.Advance(wait)
	if _, blocked := l.Blocked(ip); blocked {
		t.Error("still blocked after the oldest failure left the window")
	}
}

func TestLimiterGroupsIPv6Networks(t *testing.T) {
	l := NewLimiter(clock.NewFake(t0))
	for i := range MaxFailures {
		l.Fail(netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 15: byte(i)}))
	}
	if _, blocked := l.Blocked(netip.MustParseAddr("2001:db8::ffff")); !blocked {
		t.Error("addresses in one /64 must count together")
	}
	if _, blocked := l.Blocked(netip.MustParseAddr("::ffff:192.168.1.20")); blocked {
		t.Error("unrelated mapped IPv4 address is blocked")
	}
}

func TestLimiterStaysBounded(t *testing.T) {
	l := NewLimiter(clock.NewFake(t0))
	for i := range maxTracked + 100 {
		l.Fail(netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}))
	}
	if n := len(l.fails); n > maxTracked {
		t.Errorf("tracking %d addresses, cap is %d", n, maxTracked)
	}
}
