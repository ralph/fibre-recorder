// Package discovery announces the recorder on the local network with Bonjour
// (multicast DNS, RFC 6762, and DNS-SD, RFC 6763), so that apps find it
// without an address (spec §7.2). It announces this one service and nothing
// else, next to whatever the system has for that (mDNSResponder, Avahi).
package discovery

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"time"

	"github.com/ralph/fibre-recorder/internal/clock"
	"github.com/ralph/fibre-recorder/internal/netaddr"
)

const (
	// pollEvery is how often the network interfaces are looked at: a cable is
	// plugged in, a laptop has changed the network.
	pollEvery = 15 * time.Second
	// pause is the shortest time between two messages to the same network
	// (RFC 6762 §6).
	pause = time.Second
)

// Service is what's announced.
type Service struct {
	ID   string        // the server's id
	Name func() string // for people; it can change
	// Listen is where the server listens: on all addresses or on one.
	Listen netip.AddrPort
	TLS    bool
}

// at reports whether the server can be reached at ip by those who may.
func (s Service) at(ip netip.Addr) bool {
	only := s.Listen.Addr().Unmap()
	return ip.Is4() && !netaddr.IsPublic(ip) && (only.IsUnspecified() || only == ip)
}

// link is a network the recorder is connected to.
type link struct {
	name  string
	index int // an interface that comes back by the same name has a new one
	addrs []netip.Prefix
}

func (l link) ips() []netip.Addr {
	ips := make([]netip.Addr, len(l.addrs))
	for i, p := range l.addrs {
		ips[i] = p.Addr()
	}
	return ips
}

func (l link) same(o link) bool { return l.index == o.index && slices.Equal(l.addrs, o.addrs) }

// has reports whether ip is in this network.
func (l link) has(ip netip.Addr) bool {
	return slices.ContainsFunc(l.addrs, func(p netip.Prefix) bool { return p.Contains(ip) })
}

// network is the socket, and something else in tests.
type network interface {
	links() ([]link, error)
	join(link) error
	leave(link) error
	// multicast sends to everybody on a link.
	multicast(link, []byte) error
	// send sends to one address there.
	send(link, netip.AddrPort, []byte) error
	// receive also returns the index of the interface.
	receive([]byte) (size, index int, from netip.AddrPort, err error)
	Close() error
}

// Run announces the service until ctx ends. It only logs what goes wrong:
// the recorder works without it.
func Run(ctx context.Context, s Service, clk clock.Clock, log *slog.Logger) {
	if s.Listen.Addr().Unmap().IsLoopback() {
		return // there's nobody to tell
	}
	n, err := listen()
	if err != nil {
		log.Warn("apps can't find the recorder by themselves: Bonjour doesn't work here", "err", err)
		return
	}
	run(ctx, s, n, clk, log)
}

// packet is a question, or what went wrong while waiting for one.
type packet struct {
	index int // of the interface
	from  netip.AddrPort
	data  []byte
	err   error
}

func run(ctx context.Context, s Service, n network, clk clock.Clock, log *slog.Logger) {
	r := &responder{service: s, names: s.names(), net: n, log: log, warned: map[string]bool{}}
	packets := make(chan packet)
	done := make(chan struct{})
	go func() {
		defer close(done)
		receive(ctx, n, clk, packets)
	}()
	defer func() {
		r.bye()
		n.Close()
		<-done
	}()
	var poll time.Time
	for {
		now := clk.Now()
		if !now.Before(poll) {
			r.refresh(now)
			poll = now.Add(pollEvery)
		}
		select {
		case <-ctx.Done():
			return
		case p := <-packets:
			if p.err != nil {
				r.warn("", p.err)
			} else {
				r.handle(p, clk.Now())
			}
		case <-clk.After(r.flush(now, poll).Sub(now)):
		}
	}
}

func receive(ctx context.Context, n network, clk clock.Clock, packets chan<- packet) {
	b := make([]byte, 9000) // the most there can be (RFC 6762 §17)
	for {
		size, index, from, err := n.receive(b)
		if errors.Is(err, net.ErrClosed) {
			return
		}
		// Most of what is sent on a network are answers, with this bit.
		if err == nil && (size < 3 || b[2]&0x80 != 0) {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case packets <- packet{index, from, bytes.Clone(b[:size]), err}:
		}
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-clk.After(time.Second):
			}
		}
	}
}

type responder struct {
	service Service
	names   names
	net     network
	log     *slog.Logger

	active []*active
	looked time.Time // when refresh ran last
	warned map[string]bool
}

// active is a link the recorder is announced on.
type active struct {
	link
	due   time.Time // when to send the next message; zero: nothing to say
	again bool      // and once more after that
	last  time.Time // when the last one was sent
	lost  bool      // that failed
}

// refresh looks for changes of the network and of the name.
func (r *responder) refresh(now time.Time) {
	// After a sleep the others may have forgotten the recorder. Round leaves
	// the time of day, as the other clock stands still meanwhile.
	today := now.Round(0)
	slept := !r.looked.IsZero() && today.Sub(r.looked) > 2*pollEvery
	r.looked = today
	links, err := r.net.links()
	if err != nil {
		r.warn("", err)
		return
	}
	for i := range links {
		links[i].addrs = slices.DeleteFunc(links[i].addrs, func(p netip.Prefix) bool { return !r.service.at(p.Addr()) })
	}
	links = slices.DeleteFunc(links, func(l link) bool { return len(l.addrs) == 0 })
	// First those that are gone: a socket can be in few groups at a time, on
	// Linux 20, also counting interfaces that don't exist any more.
	r.active = slices.DeleteFunc(r.active, func(a *active) bool {
		gone := !slices.ContainsFunc(links, a.same)
		if gone {
			r.net.leave(a.link) // fails if the system has done it already
		}
		return gone
	})
	n := r.service.names()
	renamed := !slices.Equal(n.txt, r.names.txt)
	if renamed {
		r.bye()
		r.names = n
	}
	for _, a := range r.active {
		if renamed || slept || a.lost {
			a.due, a.again = now, true
		}
	}
	for _, l := range links {
		if slices.ContainsFunc(r.active, func(a *active) bool { return a.same(l) }) {
			continue
		}
		if err := r.net.join(l); err != nil {
			r.warn(l.name, err)
			continue
		}
		r.active = append(r.active, &active{link: l, due: now, again: true})
	}
}

// warn logs a problem once, not for each interface: containers come and go.
func (r *responder) warn(name string, err error) {
	if key := err.Error(); !r.warned[key] {
		r.warned[key] = true
		r.log.Warn("apps may not find the recorder on a network by themselves", "interface", name, "err", err)
	}
}

// flush sends what is due and returns when the next message is, at most next.
func (r *responder) flush(now, next time.Time) time.Time {
	for _, a := range r.active {
		if a.due.IsZero() {
			continue
		}
		if !a.due.After(now) {
			a.lost = !r.announce(a, false)
			a.last, a.due = now, time.Time{}
			if a.again {
				a.due, a.again = now.Add(pause), false
			}
		}
		if !a.due.IsZero() && a.due.Before(next) {
			next = a.due
		}
	}
	return next
}

func (r *responder) announce(a *active, bye bool) (ok bool) {
	b, err := answer{names: r.names, port: r.service.Listen.Port(), addrs: a.ips(), bye: bye}.pack()
	if err == nil {
		err = r.net.multicast(a.link, b)
	}
	if err != nil {
		r.warn(a.name, err)
	}
	return err == nil
}

// bye tells the networks that the recorder is gone, at least by this name.
func (r *responder) bye() {
	for _, a := range r.active {
		r.announce(a, true)
	}
}

// handle answers a question.
func (r *responder) handle(p packet, now time.Time) {
	q, ours := parse(p.data, r.names)
	if !ours {
		return
	}
	from := p.from.Addr().Unmap()
	for _, a := range r.active {
		// Only neighbours: answers are larger than questions, and somebody
		// on the internet could have them sent to others.
		if a.index != p.index || !a.has(from) {
			continue
		}
		if p.from.Port() != mdnsPort { // a simple DNS client, e.g. dig
			b, err := answer{names: r.names, port: r.service.Listen.Port(), addrs: a.ips(), id: q.id, question: &q.question}.pack()
			if err == nil {
				err = r.net.send(a.link, netip.AddrPortFrom(from, p.from.Port()), b)
			}
			if err != nil {
				r.warn(a.name, err)
			}
			return
		}
		// A little later, as others may answer the same question. All who
		// have asked until then get the same answer.
		due := now.Add(20*time.Millisecond + rand.N(100*time.Millisecond))
		if next := a.last.Add(pause); next.After(due) {
			due = next
		}
		if a.due.IsZero() || due.Before(a.due) {
			a.due = due
		}
	}
}
