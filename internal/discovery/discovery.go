// Package discovery announces the recorder on the local network with Bonjour
// (multicast DNS, RFC 6762, and DNS-SD, RFC 6763), so that apps find it
// without an address (spec §7.2). It announces this one service and nothing
// else, next to whatever the system has for that (mDNSResponder, Avahi).
package discovery

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"time"

	"fibre-recorder/internal/clock"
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
	Port int
	// Addr is the only address the server listens on, if it isn't all.
	Addr netip.Addr
	TLS  bool
}

// link is a network the recorder is connected to.
type link struct {
	name  string
	addrs []netip.Prefix // IPv4, local ones only
}

func (l link) ips() []netip.Addr {
	ips := make([]netip.Addr, len(l.addrs))
	for i, p := range l.addrs {
		ips[i] = p.Addr()
	}
	return ips
}

// has reports whether ip is in this network.
func (l link) has(ip netip.Addr) bool {
	return slices.ContainsFunc(l.addrs, func(p netip.Prefix) bool { return p.Contains(ip) })
}

// network is the socket, and something else in tests.
type network interface {
	links() ([]link, error)
	join(link) error
	// multicast sends to everybody on a link.
	multicast(link, []byte) error
	send(netip.AddrPort, []byte) error
	receive([]byte) (int, netip.AddrPort, error)
	Close() error
}

// Run announces the service until ctx ends. It only logs what goes wrong:
// the recorder works without it.
func Run(ctx context.Context, s Service, clk clock.Clock, log *slog.Logger) {
	n, err := listen(s.Addr)
	if err != nil {
		log.Warn("apps can't find the recorder by themselves: Bonjour doesn't work here", "err", err)
		return
	}
	run(ctx, s, n, clk, log)
}

type packet struct {
	from netip.AddrPort
	data []byte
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
			r.handle(p, clk.Now())
		case <-clk.After(r.flush(now, poll).Sub(now)):
		}
	}
}

func receive(ctx context.Context, n network, clk clock.Clock, packets chan<- packet) {
	for {
		b := make([]byte, 9000) // the most there can be (RFC 6762 §17)
		size, from, err := n.receive(b)
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-clk.After(time.Second):
				continue
			}
		}
		select {
		case <-ctx.Done():
			return
		case packets <- packet{from, b[:size]}:
		}
	}
}

type responder struct {
	service Service
	names   names
	net     network
	log     *slog.Logger

	active []*active
	warned map[string]bool
}

// active is a link the recorder is announced on.
type active struct {
	link
	due   time.Time // when to send the next message; zero: nothing to say
	again bool      // and once more after that
	meta  bool      // with the service type
	last  time.Time // when the last one was sent
}

// refresh looks for changes of the network and of the name.
func (r *responder) refresh(now time.Time) {
	links, err := r.net.links()
	if err != nil {
		r.warn("all", err)
		return
	}
	renamed := false
	if n := r.service.names(); n.instance != r.names.instance || !slices.Equal(n.txt, r.names.txt) {
		r.bye()
		r.names, renamed = n, true
	}
	old := r.active
	r.active = nil
	for _, l := range links {
		i := slices.IndexFunc(old, func(a *active) bool { return a.name == l.name })
		if i < 0 || !slices.Equal(old[i].addrs, l.addrs) {
			if err := r.net.join(l); err != nil {
				r.warn(l.name, err)
				continue
			}
			r.active = append(r.active, &active{link: l, due: now, again: true})
			continue
		}
		a := old[i]
		if renamed {
			a.due, a.again = now, true
		}
		r.active = append(r.active, a)
	}
}

// warn logs a problem with an interface once.
func (r *responder) warn(name string, err error) {
	if key := name + ": " + err.Error(); !r.warned[key] {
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
			r.announce(a, false)
			a.last, a.due, a.meta = now, time.Time{}, false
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

func (r *responder) announce(a *active, bye bool) {
	b, err := answer{names: r.names, port: r.service.Port, addrs: a.ips(), meta: a.meta, bye: bye}.pack()
	if err == nil {
		err = r.net.multicast(a.link, b)
	}
	if err != nil {
		r.warn(a.name, err)
	}
}

// bye tells the networks that the recorder is gone, at least by this name.
func (r *responder) bye() {
	for _, a := range r.active {
		a.meta = false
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
		if !a.has(from) {
			continue
		}
		if p.from.Port() != mdnsPort { // a simple DNS client, e.g. dig
			b, err := answer{names: r.names, port: r.service.Port, addrs: a.ips(), meta: q.meta, id: q.id, question: &q.question}.pack()
			if err == nil {
				r.net.send(netip.AddrPortFrom(from, p.from.Port()), b)
			}
			return
		}
		// A little later, as others may answer the same question. All who
		// have asked until then get the same answer.
		a.meta = a.meta || q.meta
		due := now.Add(20*time.Millisecond + rand.N(100*time.Millisecond))
		if next := a.last.Add(pause); next.After(due) {
			due = next
		}
		if a.due.IsZero() || due.Before(a.due) {
			a.due = due
		}
	}
}
