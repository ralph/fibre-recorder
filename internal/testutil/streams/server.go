// Package streams is the synthetic television that tests record: a server
// for MPEG-TS relays and live HLS with faults on demand, and media made by
// ffmpeg. Nothing in it touches a real channel.
package streams

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/egress"
)

// Host is the name the test server answers to.
const Host = "iptv.example.invalid"

// Server is a web server that egress clients reach as Host: the source
// policy refuses loopback, so Client maps the name to a public address and
// connects that to the server.
type Server struct {
	mux      *http.ServeMux
	mu       sync.Mutex
	requests []Request
	faults   map[string][]int
	srv      *httptest.Server
}

// Request is a request the server got.
type Request struct {
	Path, Range, UserAgent string
}

// NewServer starts a server that ends with the test. Its network is in
// memory, so it works in a synctest bubble, where time is fake.
func NewServer(t testing.TB) *Server {
	s := &Server{mux: http.NewServeMux(), faults: map[string][]int{}}
	s.srv = httptest.NewTestServer(t, http.HandlerFunc(s.serve))
	return s
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests = append(s.requests, Request{r.URL.Path, r.Header.Get("Range"), r.UserAgent()})
	status := 0
	if f := s.faults[r.URL.Path]; len(f) > 0 {
		status, s.faults[r.URL.Path] = f[0], f[1:]
	}
	s.mu.Unlock()
	if status != 0 && status != http.StatusOK {
		http.Error(w, "fault", status)
		return
	}
	s.mux.ServeHTTP(w, r)
}

// Handle serves pattern with h.
func (s *Server) Handle(pattern string, h http.Handler) { s.mux.Handle(pattern, h) }

// Fail answers the next requests for path with these statuses; 200 lets one
// through.
func (s *Server) Fail(path string, statuses ...int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults[path] = append(s.faults[path], statuses...)
}

// Requests lists what the server was asked for.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// Count is how often path was asked for.
func (s *Server) Count(path string) int {
	n := 0
	for _, r := range s.Requests() {
		if r.Path == path {
			n++
		}
	}
	return n
}

// URL is the address of path, with a token that must never be logged.
func (s *Server) URL(path string) string { return "http://" + Host + path + "?token=hunter2" }

// Client is an egress client with the real source policy that finds Host.
func (s *Server) Client() *egress.Client {
	return egress.New(egress.Options{
		AllowPrivate: func() bool { return true },
		UserAgent:    "fibre-recorder-test",
		Lookup: func(_ context.Context, host string) ([]netip.Addr, error) {
			if host != Host {
				return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
			}
			return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
		},
		Dial: func(ctx context.Context, network string, _ netip.AddrPort) (net.Conn, error) {
			// The in-memory network is behind the server's own client.
			return s.srv.Client().Transport.(*http.Transport).DialContext(ctx, network, "example.com:80")
		},
		OwnAddrs: func() ([]netip.Addr, error) { return nil, nil },
	})
}

// Start is when the test programme starts, for date-times.
var Start = time.Date(2026, 12, 13, 20, 0, 0, 0, time.UTC)
