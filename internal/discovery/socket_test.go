package discovery

import (
	"context"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/ralph/fibre-recorder/internal/clock"
)

// With real sockets, next to whatever else uses the port on this computer.
func TestSocket(t *testing.T) {
	s, err := listen()
	if err != nil {
		t.Fatal(err)
	}
	links, err := s.links()
	if err != nil {
		t.Fatal(err)
	}
	service := Service{ID: serverID, Name: func() string { return "Test" }, Listen: netip.MustParseAddrPort("[::]:8080")}
	if !slices.ContainsFunc(links, func(l link) bool { return slices.ContainsFunc(l.ips(), service.at) }) {
		t.Skip("there's no local network")
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		run(ctx, service, s, clock.Real{}, slog.New(slog.NewTextHandler(t.Output(), nil)))
	}()
	defer func() { cancel(); <-done }()

	c, err := net.ListenUDP("udp4", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	q := dnsmessage.Message{Questions: []dnsmessage.Question{question("Test [1a2b3c4d]."+serviceType, dnsmessage.TypeSRV)}}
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
