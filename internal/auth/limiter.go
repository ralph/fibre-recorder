package auth

import (
	"net/netip"
	"sync"
	"time"

	"github.com/ralph/fibre-recorder/internal/clock"
)

// Failed attempts allowed per client address before it is refused (spec §8.1).
const (
	MaxFailures   = 10
	FailureWindow = 15 * time.Minute
	maxTracked    = 10_000 // addresses remembered at once; bounds memory under a spread attack
)

// Limiter counts failed authentication and pairing attempts per client and
// refuses a client that failed MaxFailures times within FailureWindow.
type Limiter struct {
	clk       clock.Clock
	mu        sync.Mutex
	fails     map[netip.Prefix][]time.Time
	lastSweep time.Time
}

func NewLimiter(clk clock.Clock) *Limiter {
	return &Limiter{clk: clk, fails: map[netip.Prefix][]time.Time{}}
}

// key groups IPv6 clients by /64: one network can hold many addresses.
func key(ip netip.Addr) netip.Prefix {
	ip = ip.Unmap()
	bits := 32
	if ip.Is6() {
		bits = 64
	}
	p, _ := ip.Prefix(bits)
	return p
}

// Blocked reports whether ip is refused now, and for how long.
func (l *Limiter) Blocked(ip netip.Addr) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	k := key(ip)
	now := l.clk.Now()
	f := recent(l.fails[k], now)
	if len(f) == 0 {
		delete(l.fails, k)
		return 0, false
	}
	l.fails[k] = f
	if len(f) < MaxFailures {
		return 0, false
	}
	return f[len(f)-MaxFailures].Add(FailureWindow).Sub(now), true
}

// Fail records a failed attempt from ip.
func (l *Limiter) Fail(ip netip.Addr) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clk.Now()
	k := key(ip)
	if _, ok := l.fails[k]; !ok && len(l.fails) >= maxTracked {
		// Drop what has expired (at most once a minute: a sweep holds the
		// lock), else one arbitrary entry.
		if now.Sub(l.lastSweep) >= time.Minute {
			l.lastSweep = now
			for k2, f := range l.fails {
				if len(recent(f, now)) == 0 {
					delete(l.fails, k2)
				}
			}
		}
		if len(l.fails) >= maxTracked {
			for k2 := range l.fails {
				delete(l.fails, k2)
				break
			}
		}
	}
	l.fails[k] = append(recent(l.fails[k], now), now)
}

// recent drops failures older than the window.
func recent(f []time.Time, now time.Time) []time.Time {
	i := 0
	for i < len(f) && now.Sub(f[i]) >= FailureWindow {
		i++
	}
	return f[i:]
}
