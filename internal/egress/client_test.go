package egress

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// world is a fake network: names resolve to the addresses given, and every
// allowed address is served by one local test server.
type world struct {
	t       *testing.T
	srv     *httptest.Server
	mu      sync.Mutex
	names   map[string][]string // host → addresses, one list per lookup (the last repeats)
	lookups map[string]int
	dialed  []netip.AddrPort
	private atomic.Bool
	own     []netip.Addr
}

func newWorld(t *testing.T, h http.Handler) *world {
	w := &world{t: t, srv: httptest.NewServer(h), names: map[string][]string{}, lookups: map[string]int{}}
	t.Cleanup(w.srv.Close)
	w.private.Store(true)
	return w
}

func (w *world) client() *Client {
	return New(Options{
		AllowPrivate: w.private.Load,
		UserAgent:    "fibre-recorder-test",
		Lookup: func(_ context.Context, host string) ([]netip.Addr, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			list, ok := w.names[host]
			if !ok {
				return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
			}
			i := min(w.lookups[host], len(list)-1)
			w.lookups[host]++
			return []netip.Addr{netip.MustParseAddr(list[i])}, nil
		},
		Dial: func(ctx context.Context, network string, addr netip.AddrPort) (net.Conn, error) {
			w.mu.Lock()
			w.dialed = append(w.dialed, addr)
			w.mu.Unlock()
			var d net.Dialer
			return d.DialContext(ctx, network, w.srv.Listener.Addr().String())
		},
		OwnAddrs: func() ([]netip.Addr, error) { return w.own, nil },
	})
}

func (w *world) name(host string, addrs ...string) { w.names[host] = addrs }

func read(t *testing.T, c *Client, url string, limit int64) (string, error) {
	t.Helper()
	body, err := c.Get(t.Context(), url, limit)
	if err != nil {
		return "", err
	}
	defer body.Close()
	b, err := io.ReadAll(body)
	return string(b), err
}

func wantBlocked(t *testing.T, err error, what string) {
	t.Helper()
	var be *BlockedError
	var fe *Error
	if !errors.As(err, &be) || !errors.As(err, &fe) {
		t.Errorf("%s: %v, want a BlockedError inside an egress Error", what, err)
	}
}

func hello(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "hello ", r.UserAgent()) }

func TestGetAllowed(t *testing.T) {
	w := newWorld(t, http.HandlerFunc(hello))
	w.name("iptv.example.invalid", "203.0.113.10")
	w.name("tvheadend.example.invalid", "192.168.1.10")
	c := w.client()
	for _, u := range []string{"http://iptv.example.invalid/list.m3u", "http://tvheadend.example.invalid:9981/playlist", "http://203.0.113.11/x"} {
		if got, err := read(t, c, u, 100); err != nil || got != "hello fibre-recorder-test" {
			t.Errorf("%s: %q, %v", u, got, err)
		}
	}
	if want := netip.MustParseAddrPort("192.168.1.10:9981"); !contains(w.dialed, want) {
		t.Errorf("dialed %v, want %v among them", w.dialed, want)
	}
}

func contains(list []netip.AddrPort, a netip.AddrPort) bool {
	for _, x := range list {
		if x == a {
			return true
		}
	}
	return false
}

func TestBlockedDestinations(t *testing.T) {
	w := newWorld(t, http.HandlerFunc(hello))
	targets := map[string]string{
		"loopback":       "127.0.0.1",
		"loopback-v6":    "::1",
		"metadata":       "169.254.169.254",
		"link-local-v6":  "fe80::1",
		"multicast":      "224.0.0.251",
		"unspecified":    "0.0.0.0",
		"mapped":         "::ffff:127.0.0.1",
		"nat64-loopback": "64:ff9b::7f00:1",
		"6to4-loopback":  "2002:7f00:1::1",
	}
	for name, ip := range targets {
		w.name(name+".example.invalid", ip)
	}
	c := w.client()
	for name := range targets {
		_, err := read(t, c, "http://"+name+".example.invalid/", 100)
		wantBlocked(t, err, name)
	}
	for _, u := range []string{"http://127.0.0.1:8080/", "http://[::1]/", "http://169.254.169.254/latest/meta-data/"} {
		_, err := read(t, c, u, 100)
		wantBlocked(t, err, u)
	}
	if len(w.dialed) > 0 {
		t.Errorf("connected to %v", w.dialed)
	}
}

func TestAllowPrivateIsLive(t *testing.T) {
	w := newWorld(t, http.HandlerFunc(hello))
	w.name("tvheadend.example.invalid", "192.168.1.10")
	c := w.client()
	w.private.Store(false)
	_, err := read(t, c, "http://tvheadend.example.invalid/", 100)
	wantBlocked(t, err, "private with allow_private off")
	w.private.Store(true)
	if _, err := read(t, c, "http://tvheadend.example.invalid/", 100); err != nil {
		t.Errorf("private with allow_private on: %v", err)
	}
}

func TestOwnAddressBlocked(t *testing.T) {
	w := newWorld(t, http.HandlerFunc(hello))
	w.own = []netip.Addr{netip.MustParseAddr("192.168.1.20")}
	w.name("me.example.invalid", "192.168.1.20")
	_, err := read(t, w.client(), "http://me.example.invalid:8080/api/v1/info", 100)
	wantBlocked(t, err, "own address")
}

func TestRebinding(t *testing.T) {
	// Each response closes its connection, so the second fetch dials again
	// and resolves again: now to loopback.
	w := newWorld(t, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Connection", "close")
		hello(rw, r)
	}))
	w.name("rebind.example.invalid", "203.0.113.10", "127.0.0.1")
	c := w.client()
	if _, err := read(t, c, "http://rebind.example.invalid/", 100); err != nil {
		t.Fatalf("first fetch: %v", err)
	}
	_, err := read(t, c, "http://rebind.example.invalid/", 100)
	wantBlocked(t, err, "rebound name")
}

func TestRedirects(t *testing.T) {
	w := newWorld(t, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/hop/"):
			var n int
			fmt.Sscanf(r.URL.Path, "/hop/%d", &n)
			if n == 0 {
				hello(rw, r)
				return
			}
			http.Redirect(rw, r, fmt.Sprintf("/hop/%d", n-1), http.StatusFound)
		case r.URL.Path == "/to-metadata":
			http.Redirect(rw, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
		case r.URL.Path == "/to-name":
			http.Redirect(rw, r, "http://internal.example.invalid/", http.StatusMovedPermanently)
		case r.URL.Path == "/to-file":
			http.Redirect(rw, r, "file:///etc/passwd", http.StatusFound)
		}
	}))
	w.name("iptv.example.invalid", "203.0.113.10")
	w.name("internal.example.invalid", "127.0.0.1")
	c := w.client()
	if _, err := read(t, c, "http://iptv.example.invalid/hop/5", 100); err != nil {
		t.Errorf("5 redirects: %v", err)
	}
	if _, err := read(t, c, "http://iptv.example.invalid/hop/6", 100); err == nil || !strings.Contains(err.Error(), "more than 5 redirects") {
		t.Errorf("6 redirects: %v", err)
	}
	_, err := read(t, c, "http://iptv.example.invalid/to-metadata", 100)
	wantBlocked(t, err, "redirect to metadata")
	_, err = read(t, c, "http://iptv.example.invalid/to-name", 100)
	wantBlocked(t, err, "redirect to a name for loopback")
	if _, err := read(t, c, "http://iptv.example.invalid/to-file", 100); err == nil || !strings.Contains(err.Error(), "not http or https") {
		t.Errorf("redirect to file: %v", err)
	}
}

func TestSchemes(t *testing.T) {
	c := newWorld(t, http.HandlerFunc(hello)).client()
	for _, u := range []string{"file:///etc/passwd", "ftp://example.invalid/x", "gopher://example.invalid/"} {
		if _, err := read(t, c, u, 100); err == nil {
			t.Errorf("%s: no error", u)
		}
	}
}

func TestSizeCaps(t *testing.T) {
	w := newWorld(t, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		body := strings.Repeat("x", 100)
		if r.URL.Path == "/chunked" {
			rw.(http.Flusher).Flush() // no Content-Length
		} else {
			rw.Header().Set("Content-Length", "100")
		}
		io.WriteString(rw, body)
	}))
	w.name("iptv.example.invalid", "203.0.113.10")
	c := w.client()
	for _, path := range []string{"/sized", "/chunked"} {
		u := "http://iptv.example.invalid" + path
		if got, err := read(t, c, u, 100); err != nil || len(got) != 100 {
			t.Errorf("%s at the limit: %d bytes, %v", path, len(got), err)
		}
		got, err := read(t, c, u, 99)
		if !errors.Is(err, ErrTooLarge) {
			t.Errorf("%s over the limit: %v, want ErrTooLarge", path, err)
		}
		if len(got) > 99 {
			t.Errorf("%s: read %d bytes past a 99-byte limit", path, len(got))
		}
	}
}

func TestStatusError(t *testing.T) {
	w := newWorld(t, http.NotFoundHandler())
	w.name("iptv.example.invalid", "203.0.113.10")
	_, err := read(t, w.client(), "http://iptv.example.invalid/gone", 100)
	var se *StatusError
	if !errors.As(err, &se) || se.Code != 404 {
		t.Errorf("%v, want a 404 StatusError", err)
	}
}

func TestErrorsNeverQuoteTheURL(t *testing.T) {
	const secret = "s3cr3tpw"
	w := newWorld(t, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(rw, r, "http://169.254.169.254/?password="+secret, http.StatusFound)
			return
		}
		http.Error(rw, "no", http.StatusForbidden)
	}))
	w.name("iptv.example.invalid", "203.0.113.10")
	w.name("lan.example.invalid", "192.168.1.10")
	w.private.Store(false)
	c := w.client()
	urls := []string{
		"http://u:" + secret + "@iptv.example.invalid/get.php?username=u&password=" + secret, // 403
		"http://iptv.example.invalid/redirect?token=" + secret,                               // blocked redirect
		"http://lan.example.invalid/" + secret + "/list.m3u",                                 // private refused
		"http://nowhere.example.invalid/" + secret,                                           // DNS failure
		"http://iptv.example.invalid/%zz" + secret,                                           // unparsable
		"ftp://iptv.example.invalid/" + secret,                                               // scheme
	}
	for _, u := range urls {
		_, err := read(t, c, u, 100)
		if err == nil {
			t.Errorf("%s: no error", u)
			continue
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error quotes the secret: %v", err)
		}
		var fe *Error
		if !errors.As(err, &fe) {
			t.Errorf("%v is not an egress Error", err)
		}
	}
}

func TestOpenStreams(t *testing.T) {
	w := newWorld(t, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		io.WriteString(rw, strings.Repeat("ts", 1000))
	}))
	w.name("iptv.example.invalid", "203.0.113.10")
	w.name("lo.example.invalid", "127.0.0.1")
	c := w.client()
	body, err := c.Open(t.Context(), "http://iptv.example.invalid/live/1.ts")
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(body)
	body.Close()
	if err != nil || len(b) != 2000 {
		t.Errorf("stream: %d bytes, %v", len(b), err)
	}
	_, err = c.Open(t.Context(), "http://lo.example.invalid/live/1.ts")
	wantBlocked(t, err, "stream to loopback")
}

func TestIgnoresProxyEnvironment(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://192.168.1.99:3128")
	t.Setenv("http_proxy", "http://192.168.1.99:3128")
	w := newWorld(t, http.HandlerFunc(hello))
	w.name("iptv.example.invalid", "203.0.113.10")
	if _, err := read(t, w.client(), "http://iptv.example.invalid/", 100); err != nil {
		t.Fatal(err)
	}
	if want := netip.MustParseAddrPort("203.0.113.10:80"); len(w.dialed) != 1 || w.dialed[0] != want {
		t.Errorf("dialed %v, want only %v", w.dialed, want)
	}
}
