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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// world is a fake network: names resolve to the addresses given, and every
// allowed address is served by one local test server, except those in hang,
// whose dials wait until they are cancelled.
type world struct {
	srv     *httptest.Server
	mu      sync.Mutex
	names   map[string][]string // host → one comma-separated answer per lookup (the last repeats)
	lookups map[string]int
	dialed  []netip.AddrPort
	hang    map[netip.Addr]bool
	private atomic.Bool
	own     []netip.Addr
}

func newWorld(t *testing.T, h http.Handler) *world {
	w := &world{srv: httptest.NewServer(h), names: map[string][]string{}, lookups: map[string]int{}, hang: map[netip.Addr]bool{}}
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
			answers, ok := w.names[host]
			if !ok {
				return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
			}
			i := min(w.lookups[host], len(answers)-1)
			w.lookups[host]++
			var ips []netip.Addr
			for _, a := range strings.Split(answers[i], ",") {
				ips = append(ips, netip.MustParseAddr(a))
			}
			return ips, nil
		},
		Dial: func(ctx context.Context, network string, addr netip.AddrPort) (net.Conn, error) {
			w.mu.Lock()
			w.dialed = append(w.dialed, addr)
			hang := w.hang[addr.Addr()]
			w.mu.Unlock()
			if hang {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			var d net.Dialer
			return d.DialContext(ctx, network, w.srv.Listener.Addr().String())
		},
		OwnAddrs: func() ([]netip.Addr, error) { return w.own, nil },
	})
}

func (w *world) name(host string, answers ...string) { w.names[host] = answers }

func read(t *testing.T, c *Client, url string, limit int64) (string, error) {
	t.Helper()
	resp, err := c.Fetch(t.Context(), Request{URL: url, Limit: limit})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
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

func TestFetchAllowed(t *testing.T) {
	w := newWorld(t, http.HandlerFunc(hello))
	w.name("iptv.example.invalid", "203.0.113.10")
	w.name("tvheadend.example.invalid", "192.168.1.10")
	c := w.client()
	for _, u := range []string{"http://iptv.example.invalid/list.m3u", "http://tvheadend.example.invalid:9981/playlist", "http://203.0.113.11/x"} {
		if got, err := read(t, c, u, 100); err != nil || got != "hello fibre-recorder-test" {
			t.Errorf("%s: %q, %v", u, got, err)
		}
	}
	if want := netip.MustParseAddrPort("192.168.1.10:9981"); !slices.Contains(w.dialed, want) {
		t.Errorf("dialed %v, want %v among them", w.dialed, want)
	}
}

func TestRequestAndResponse(t *testing.T) {
	w := newWorld(t, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			http.Redirect(rw, r, "http://cdn.example.invalid/new/list.m3u8", http.StatusFound)
			return
		}
		rw.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		rw.WriteHeader(http.StatusPartialContent)
		fmt.Fprint(rw, r.UserAgent(), " ", r.Header.Get("Range"))
	}))
	w.name("iptv.example.invalid", "203.0.113.10")
	w.name("cdn.example.invalid", "203.0.113.20")
	resp, err := w.client().Fetch(t.Context(), Request{
		URL:    "http://iptv.example.invalid/old",
		Limit:  100,
		Header: http.Header{"User-Agent": {"Player/1.0"}, "Range": {"bytes=0-9"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "Player/1.0 bytes=0-9" {
		t.Errorf("headers sent: %q", b)
	}
	if resp.URL.String() != "http://cdn.example.invalid/new/list.m3u8" {
		t.Errorf("URL after the redirect: %s", resp.URL)
	}
	if resp.Status != http.StatusPartialContent || resp.Header.Get("Content-Type") != "application/vnd.apple.mpegurl" {
		t.Errorf("status %d, content type %q", resp.Status, resp.Header.Get("Content-Type"))
	}
}

func TestBlockedDestinations(t *testing.T) {
	w := newWorld(t, http.HandlerFunc(hello))
	c := w.client()
	for name, ip := range map[string]string{
		"loopback":       "127.0.0.1",
		"loopback-v6":    "::1",
		"metadata":       "169.254.169.254",
		"link-local-v6":  "fe80::1",
		"multicast":      "224.0.0.251",
		"unspecified":    "0.0.0.0",
		"mapped":         "::ffff:127.0.0.1",
		"nat64-loopback": "64:ff9b::7f00:1",
		"6to4-loopback":  "2002:7f00:1::1",
	} {
		w.name(name+".example.invalid", ip)
		_, err := read(t, c, "http://"+name+".example.invalid/", 100)
		wantBlocked(t, err, name)
	}
	for _, u := range []string{"http://127.0.0.1:8080/", "http://[::1]/", "http://169.254.169.254/latest/meta-data/", "http://[fe80::1%25eth0]:8001/list.m3u"} {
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
	// The connection from the last fetch is idle in the pool now: switching
	// the setting off must not reuse it.
	w.private.Store(false)
	_, err = read(t, c, "http://tvheadend.example.invalid/", 100)
	wantBlocked(t, err, "private after switching allow_private off")
}

func TestRedirectDropsCredentials(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]http.Header{}
	mux := http.NewServeMux()
	mux.HandleFunc("/start", func(rw http.ResponseWriter, r *http.Request) {
		http.Redirect(rw, r, r.URL.Query().Get("to"), http.StatusFound)
	})
	mux.HandleFunc("/end", func(rw http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.Host] = r.Header.Clone()
		mu.Unlock()
	})
	w := newWorld(t, mux)
	w.name("iptv.example.invalid", "203.0.113.10")
	w.name("cdn.iptv.example.invalid", "203.0.113.20")
	c := w.client()
	// A subdomain: Go would keep Authorization there by itself.
	for _, to := range []string{"/end", "http://cdn.iptv.example.invalid/end"} {
		resp, err := c.Fetch(t.Context(), Request{
			URL:    "http://iptv.example.invalid/start?token=s3cr3t&to=" + to,
			Limit:  100,
			Header: http.Header{"Authorization": {"Bearer s3cr3t"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	for host, h := range seen {
		if h.Get("Referer") != "" {
			t.Errorf("%s got Referer %q", host, h.Get("Referer"))
		}
	}
	if seen["iptv.example.invalid"].Get("Authorization") == "" {
		t.Error("same host lost Authorization")
	}
	if a := seen["cdn.iptv.example.invalid"].Get("Authorization"); a != "" {
		t.Errorf("other host got Authorization %q", a)
	}
}

func TestSlowSetupIsBounded(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	stall := func(status int) http.HandlerFunc {
		return func(rw http.ResponseWriter, r *http.Request) {
			if status == http.StatusFound {
				rw.Header().Set("Location", "/elsewhere")
			}
			rw.WriteHeader(status)
			rw.(http.Flusher).Flush()
			select { // headers sent, body held open
			case <-release:
			case <-r.Context().Done():
			}
		}
	}
	mux := http.NewServeMux()
	mux.Handle("/unavailable", stall(http.StatusServiceUnavailable))
	mux.Handle("/redirect", stall(http.StatusFound))
	w := newWorld(t, mux)
	w.name("iptv.example.invalid", "203.0.113.10")
	c := w.client()
	c.setupTimeout = 500 * time.Millisecond
	for _, path := range []string{"/unavailable", "/redirect"} {
		// The stream's own context has no deadline in real use; this one only
		// keeps a broken build from hanging the test.
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		start := time.Now()
		resp, err := c.Fetch(ctx, Request{URL: "http://iptv.example.invalid" + path, Limit: NoLimit})
		cancel()
		if err == nil {
			resp.Body.Close()
			t.Errorf("%s: no error", path)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%s took %v", path, d)
		}
	}
}

func TestUnexpectedEncodingRefused(t *testing.T) {
	w := newWorld(t, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Encoding", "gzip") // not asked for: the request has a Range
		io.WriteString(rw, "not really gzip")
	}))
	w.name("iptv.example.invalid", "203.0.113.10")
	_, err := w.client().Fetch(t.Context(), Request{URL: "http://iptv.example.invalid/seg.ts", Limit: 100, Header: http.Header{"Range": {"bytes=0-9"}}})
	if err == nil || !strings.Contains(err.Error(), "unexpected content encoding") {
		t.Errorf("%v, want an encoding error", err)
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

func TestMixedAnswerSkipsBlockedAddresses(t *testing.T) {
	w := newWorld(t, http.HandlerFunc(hello))
	w.name("mixed.example.invalid", "127.0.0.1,203.0.113.10")
	if _, err := read(t, w.client(), "http://mixed.example.invalid/", 100); err != nil {
		t.Fatal(err)
	}
	if want := []netip.AddrPort{netip.MustParseAddrPort("203.0.113.10:80")}; !slices.Equal(w.dialed, want) {
		t.Errorf("dialed %v, want %v", w.dialed, want)
	}
}

func TestDeadAddressFallsBackQuickly(t *testing.T) {
	// A dead IPv6 route: the IPv4 address starts after the fallback delay,
	// not after a full dial timeout.
	w := newWorld(t, http.HandlerFunc(hello))
	w.name("dual.example.invalid", "2001:db8::10,203.0.113.10")
	w.hang[netip.MustParseAddr("2001:db8::10")] = true
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second) // far below the 10 s dial timeout
	defer cancel()
	resp, err := w.client().Fetch(ctx, Request{URL: "http://dual.example.invalid/", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(w.dialed) != 2 || w.dialed[0].Addr().Is4() {
		t.Errorf("dialed %v, want IPv6 first, then IPv4", w.dialed)
	}
}

func TestInterleave(t *testing.T) {
	in := []netip.AddrPort{
		netip.MustParseAddrPort("[2001:db8::1]:80"), netip.MustParseAddrPort("[2001:db8::2]:80"),
		netip.MustParseAddrPort("[2001:db8::3]:80"), netip.MustParseAddrPort("203.0.113.1:80"),
	}
	want := []netip.AddrPort{in[0], in[3], in[1], in[2]}
	if got := interleave(in); !slices.Equal(got, want) {
		t.Errorf("interleave = %v, want %v", got, want)
	}
}

func TestRedirects(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/hop/{n}", func(rw http.ResponseWriter, r *http.Request) {
		var n int
		fmt.Sscan(r.PathValue("n"), &n)
		if n == 0 {
			hello(rw, r)
			return
		}
		http.Redirect(rw, r, fmt.Sprintf("/hop/%d", n-1), http.StatusFound)
	})
	mux.Handle("/to-metadata", http.RedirectHandler("http://169.254.169.254/latest/meta-data/", http.StatusFound))
	mux.Handle("/to-name", http.RedirectHandler("http://internal.example.invalid/", http.StatusMovedPermanently))
	mux.Handle("/to-file", http.RedirectHandler("file:///etc/passwd", http.StatusFound))
	w := newWorld(t, mux)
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
	if got, err := read(t, c, "http://iptv.example.invalid/to-file", 100); err == nil {
		t.Errorf("redirect to file: %q", got)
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
		if r.URL.Path == "/chunked" {
			rw.(http.Flusher).Flush() // no Content-Length
		} else {
			rw.Header().Set("Content-Length", "100")
		}
		io.WriteString(rw, strings.Repeat("x", 100))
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

func TestLimitReader(t *testing.T) {
	for _, n := range []int64{0, 1, 5, 9, 10, 11} {
		b, err := io.ReadAll(LimitReader(strings.NewReader("0123456789"), n))
		switch {
		case n >= 10 && (err != nil || string(b) != "0123456789"):
			t.Errorf("limit %d: %q, %v", n, b, err)
		case n < 10 && (!errors.Is(err, ErrTooLarge) || int64(len(b)) != n):
			t.Errorf("limit %d: %q, %v, want %d bytes and ErrTooLarge", n, b, err, n)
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
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(rw, r, "http://169.254.169.254/?password="+secret, http.StatusFound)
		case "/bad-redirect":
			rw.Header().Set("Location", "http://cdn.example.invalid/%zz?token="+secret)
			rw.WriteHeader(http.StatusFound)
		case "/bad-status", "/bad-header", "/bad-trailer":
			conn, _, err := rw.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			io.WriteString(conn, map[string]string{
				"/bad-status":  "HTTP/1.1 /x?token=" + secret + "\r\n\r\n",
				"/bad-header":  "HTTP/1.1 200 OK\r\n/x?token=" + secret + "\r\n\r\n",
				"/bad-trailer": "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n/x?token=" + secret + "\r\n\r\n",
			}[r.URL.Path])
		default:
			http.Error(rw, "no", http.StatusForbidden)
		}
	}))
	w.name("iptv.example.invalid", "203.0.113.10")
	w.name("lan.example.invalid", "192.168.1.10")
	w.private.Store(false)
	c := w.client()
	for _, u := range []string{
		"http://u:" + secret + "@iptv.example.invalid/get.php?username=u&password=" + secret, // 403
		"http://iptv.example.invalid/redirect?token=" + secret,                               // blocked redirect
		"http://iptv.example.invalid/bad-redirect",                                           // malformed Location
		"http://iptv.example.invalid/bad-status",
		"http://iptv.example.invalid/bad-header",
		"http://iptv.example.invalid/bad-trailer",
		"http://lan.example.invalid/" + secret + "/list.m3u", // private refused
		"http://nowhere.example.invalid/" + secret,           // DNS failure
		"http://iptv.example.invalid/%zz" + secret,           // unparsable
		"ftp://iptv.example.invalid/" + secret,               // scheme
	} {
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

func TestStreams(t *testing.T) {
	w := newWorld(t, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		io.WriteString(rw, strings.Repeat("ts", 1000))
	}))
	w.name("iptv.example.invalid", "203.0.113.10")
	w.name("lo.example.invalid", "127.0.0.1")
	c := w.client()
	if got, err := read(t, c, "http://iptv.example.invalid/live/1.ts", NoLimit); err != nil || len(got) != 2000 {
		t.Errorf("stream: %d bytes, %v", len(got), err)
	}
	_, err := read(t, c, "http://lo.example.invalid/live/1.ts", NoLimit)
	wantBlocked(t, err, "stream to loopback")
}

func TestRequiredSettings(t *testing.T) {
	mustPanic := func(what string, f func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s: no panic", what)
			}
		}()
		f()
	}
	mustPanic("no AllowPrivate", func() { New(Options{}) })
	c := New(Options{AllowPrivate: func() bool { return true }})
	mustPanic("zero limit", func() { c.Fetch(t.Context(), Request{URL: "http://example.invalid/"}) })
}

func TestIgnoresProxyEnvironment(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://192.168.1.99:3128")
	t.Setenv("http_proxy", "http://192.168.1.99:3128")
	w := newWorld(t, http.HandlerFunc(hello))
	w.name("iptv.example.invalid", "203.0.113.10")
	if _, err := read(t, w.client(), "http://iptv.example.invalid/", 100); err != nil {
		t.Fatal(err)
	}
	if want := []netip.AddrPort{netip.MustParseAddrPort("203.0.113.10:80")}; !slices.Equal(w.dialed, want) {
		t.Errorf("dialed %v, want %v", w.dialed, want)
	}
}
