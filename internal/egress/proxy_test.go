package egress

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"
)

// viaProxy is an HTTP client that goes through the proxy at proxyURL.
func viaProxy(proxyURL string) *http.Client {
	u, _ := url.Parse(proxyURL)
	return &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(u), DisableCompression: true}, // as ffmpeg: no Accept-Encoding
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse // as the proxy itself: the client follows
		},
	}
}

func startProxy(t *testing.T, w *world) *Proxy {
	t.Helper()
	p, err := w.client().Proxy()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}

func get(t *testing.T, c *http.Client, url string) (int, string, http.Header) {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

func TestProxyRelaysHTTP(t *testing.T) {
	var seen http.Header
	w := newWorld(t, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		rw.Header().Set("X-Source", "yes")
		fmt.Fprint(rw, "stream ", r.URL.RequestURI())
	}))
	w.name("tv.example", "203.0.113.5")
	p := startProxy(t, w)
	proxyURL, _ := p.Grant()

	code, body, h := get(t, viaProxy(proxyURL), "http://tv.example/live/1.ts?token=t")
	if code != 200 || body != "stream /live/1.ts?token=t" || h.Get("X-Source") != "yes" {
		t.Fatalf("got %d %q %v", code, body, h)
	}
	if seen.Get("Proxy-Authorization") != "" || seen.Get("Proxy-Connection") != "" {
		t.Errorf("the source saw the proxy's headers: %v", seen)
	}
	if seen.Get("Accept-Encoding") != "identity" {
		t.Errorf("Accept-Encoding %q, want identity: the bytes go through as sent", seen.Get("Accept-Encoding"))
	}
}

func TestProxyWantsAGrant(t *testing.T) {
	w := newWorld(t, http.HandlerFunc(hello))
	w.name("tv.example", "203.0.113.5")
	p := startProxy(t, w)
	proxyURL, revoke := p.Grant()

	u, _ := url.Parse(proxyURL)
	for name, cred := range map[string]*url.Userinfo{
		"none":           nil,
		"wrong password": url.UserPassword(u.User.Username(), "guess"),
	} {
		bad := *u
		bad.User = cred
		code, _, h := get(t, viaProxy(bad.String()), "http://tv.example/")
		if code != http.StatusProxyAuthRequired || !strings.HasPrefix(h.Get("Proxy-Authenticate"), "Basic") {
			t.Errorf("%s: got %d %v, want 407 with a challenge", name, code, h)
		}
	}
	if len(w.dialed) != 0 {
		t.Errorf("dialed %v without a grant", w.dialed)
	}

	revoke()
	if code, _, _ := get(t, viaProxy(proxyURL), "http://tv.example/"); code != http.StatusProxyAuthRequired {
		t.Errorf("after revoke: %d, want 407", code)
	}
}

func TestProxyKeepsThePolicy(t *testing.T) {
	w := newWorld(t, http.HandlerFunc(hello))
	w.name("rebind.example", "203.0.113.5", "127.0.0.1")
	w.own = []netip.Addr{netip.MustParseAddr("192.168.1.10")}
	p := startProxy(t, w)
	proxyURL, _ := p.Grant()
	c := viaProxy(proxyURL)

	for _, target := range []string{
		"http://127.0.0.1/",       // loopback
		"http://169.254.169.254/", // metadata
		"http://192.168.1.10/",    // the recorder itself
	} {
		if code, _, _ := get(t, c, target); code != http.StatusBadGateway {
			t.Errorf("%s: %d, want 502", target, code)
		}
	}
	if code, _, _ := get(t, c, "http://rebind.example/"); code != 200 {
		t.Fatalf("first answer allowed: %d", code)
	}
	// A new connection resolves again and meets loopback.
	w.srv.CloseClientConnections()
	if code, _, _ := get(t, c, "http://rebind.example/"); code != http.StatusBadGateway {
		t.Errorf("rebound to loopback: %d, want 502", code)
	}

	w.private.Store(false)
	if code, _, _ := get(t, c, "http://192.168.1.20/"); code != http.StatusBadGateway {
		t.Errorf("private address with allow_private off: %d, want 502", code)
	}
	for _, d := range w.dialed {
		if d.Addr().IsLoopback() || d.Addr().IsLinkLocalUnicast() || d.Addr().String() == "192.168.1.10" {
			t.Errorf("dialed %v", d)
		}
	}
}

func TestProxyPassesRedirectsOn(t *testing.T) {
	w := newWorld(t, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		http.Redirect(rw, r, "http://127.0.0.1/secret", http.StatusFound)
	}))
	w.name("tv.example", "203.0.113.5")
	p := startProxy(t, w)
	proxyURL, _ := p.Grant()

	code, _, h := get(t, viaProxy(proxyURL), "http://tv.example/")
	if code != http.StatusFound || h.Get("Location") != "http://127.0.0.1/secret" {
		t.Fatalf("got %d %v, want the redirect itself", code, h)
	}
	for _, d := range w.dialed {
		if d.Addr().IsLoopback() {
			t.Errorf("followed the redirect to %v", d)
		}
	}
}

func TestProxyRefusesOtherRequests(t *testing.T) {
	w := newWorld(t, http.HandlerFunc(hello))
	w.name("tv.example", "203.0.113.5")
	p := startProxy(t, w)
	proxyURL, _ := p.Grant()
	c := viaProxy(proxyURL)

	resp, err := c.Post("http://tv.example/", "text/plain", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d, want 405", resp.StatusCode)
	}

	// A request in origin form: not for a proxy.
	auth := authHeader(t, proxyURL)
	conn := dialProxy(t, p)
	fmt.Fprintf(conn, "GET /x HTTP/1.1\r\nHost: tv.example\r\nProxy-Authorization: %s\r\n\r\n", auth)
	if resp, err := http.ReadResponse(bufio.NewReader(conn), nil); err != nil || resp.StatusCode != http.StatusBadRequest {
		t.Errorf("origin form: %v %v, want 400", resp, err)
	}
}

func TestProxyTunnels(t *testing.T) {
	w := newWorld(t, http.HandlerFunc(hello))
	w.name("tv.example", "203.0.113.5")
	p := startProxy(t, w)
	proxyURL, revoke := p.Grant()
	auth := authHeader(t, proxyURL)

	conn := dialProxy(t, p)
	br := bufio.NewReader(conn)
	// The request through the tunnel comes right after the CONNECT, as a TLS
	// hello would.
	fmt.Fprintf(conn, "CONNECT tv.example:443 HTTP/1.1\r\nHost: tv.example:443\r\nProxy-Authorization: %s\r\n\r\n"+
		"GET /through HTTP/1.1\r\nHost: tv.example\r\nUser-Agent: tunnel\r\n\r\n", auth)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("CONNECT: %v %v", resp, err)
	}
	resp, err = http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, int64(len("hello tunnel"))))
	if string(b) != "hello tunnel" {
		t.Fatalf("through the tunnel: %q", b)
	}
	if last := w.dialed[len(w.dialed)-1]; last.String() != "203.0.113.5:443" {
		t.Errorf("dialed %v, want 203.0.113.5:443", last)
	}

	// Revoking ends the open tunnel.
	revoke()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := br.ReadByte(); err == nil {
		t.Error("the tunnel is still open after revoke")
	}
}

func TestProxyTunnelKeepsThePolicy(t *testing.T) {
	w := newWorld(t, http.HandlerFunc(hello))
	p := startProxy(t, w)
	proxyURL, _ := p.Grant()

	conn := dialProxy(t, p)
	fmt.Fprintf(conn, "CONNECT 127.0.0.1:22 HTTP/1.1\r\nHost: 127.0.0.1:22\r\nProxy-Authorization: %s\r\n\r\n", authHeader(t, proxyURL))
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil || resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("CONNECT to loopback: %v %v, want 502", resp, err)
	}
	if len(w.dialed) != 0 {
		t.Errorf("dialed %v", w.dialed)
	}
}

func TestProxyCloseEndsGrants(t *testing.T) {
	w := newWorld(t, http.HandlerFunc(hello))
	p := startProxy(t, w)
	_, revoke := p.Grant()
	p.Close()
	revoke() // after Close: harmless
	if _, err := net.Dial("tcp", p.ln.Addr().String()); err == nil {
		t.Error("the proxy still listens after Close")
	}
	if u, _ := p.Grant(); u == "" {
		t.Error("Grant after Close should still return a URL, one that doesn't work")
	}
}

func dialProxy(t *testing.T, p *Proxy) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", p.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	return conn
}

func authHeader(t *testing.T, proxyURL string) string {
	t.Helper()
	u, _ := url.Parse(proxyURL)
	r, _ := http.NewRequest(http.MethodGet, "http://x/", nil)
	pass, _ := u.User.Password()
	r.SetBasicAuth(u.User.Username(), pass)
	return r.Header.Get("Authorization")
}
