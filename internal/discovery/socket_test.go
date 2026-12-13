package discovery

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"fibre-recorder/internal/clock"
)

// With real sockets, next to whatever else uses the port on this computer.
func TestSocket(t *testing.T) {
	s, err := listen(netip.Addr{})
	if err != nil {
		t.Fatal(err)
	}
	links, err := s.links()
	if err != nil {
		t.Fatal(err)
	}
	if len(links) == 0 {
		t.Skip("there's no local network")
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		run(ctx, Service{ID: serverID, Name: func() string { return "Test" }, Port: 8080}, s, clock.Real{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	defer func() { cancel(); <-done }()

	c, err := net.ListenUDP("udp4", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	q := dnsmessage.Message{Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName("Test [1a2b3c4d]." + serviceType), Type: dnsmessage.TypeSRV, Class: dnsmessage.ClassINET}}}
	b, err := q.Pack()
	if err != nil {
		t.Fatal(err)
	}
	for range 20 { // multicast may get lost
		if _, err := c.WriteToUDPAddrPort(b, group); err != nil {
			t.Skip("there's no way to the local network:", err)
		}
		c.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
		buf := make([]byte, 9000)
		n, err := c.Read(buf)
		if err != nil {
			continue
		}
		var m dnsmessage.Message
		if err := m.Unpack(buf[:n]); err != nil || len(m.Answers) < 4 {
			t.Fatalf("%+v, %v", m, err)
		}
		return
	}
	t.Error("no answer")
}

// A server that listens on one address only is announced there only.
func TestOneAddress(t *testing.T) {
	all, err := (&socket{}).links()
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range all {
		for _, p := range l.addrs {
			one, err := (&socket{only: p.Addr()}).links()
			if err != nil || len(one) != 1 || one[0].name != l.name || len(one[0].addrs) != 1 || one[0].addrs[0] != p {
				t.Errorf("%s: %v, %v", p, one, err)
			}
		}
	}
	for _, ip := range []string{"192.0.2.1", "2001:db8::1"} {
		if got, err := (&socket{only: netip.MustParseAddr(ip)}).links(); err != nil || len(got) > 0 {
			t.Errorf("%s: %v, %v", ip, got, err)
		}
	}
}
