package egress

import (
	"bufio"
	"errors"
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

// proxyWorld is a world whose tv.example is a public address, with a
// proxy and one grant.
func proxyWorld(t *testing.T, h http.Handler) (w *world, p *Proxy, proxyURL string, revoke func()) {
	t.Helper()
	w = newWorld(t, h)
	w.name("tv.example", "203.0.113.5")
	p, err := w.client().Proxy()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	proxyURL, revoke = p.Grant(nil)
	return w, p, proxyURL, revoke
}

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

// raw sends head (a request line and headers, no blank line) with the
// grant's credentials, then extra, and reads the proxy's answer.
func raw(t *testing.T, p *Proxy, proxyURL, head, extra string) (*http.Response, *bufio.Reader) {
	t.Helper()
	conn, err := net.Dial("tcp", p.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	u, _ := url.Parse(proxyURL)
	pass, _ := u.User.Password()
	auth, _ := http.NewRequest(http.MethodGet, "http://x/", nil)
	auth.SetBasicAuth(u.User.Username(), pass)
	fmt.Fprintf(conn, "%s\r\nProxy-Authorization: %s\r\n\r\n%s", head, auth.Header.Get("Authorization"), extra)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: strings.Fields(head)[0]})
	if err != nil {
		t.Fatal(err)
	}
	return resp, br
}

func TestProxyRelaysHTTP(t *testing.T) {
	var seen http.Header
	_, _, proxyURL, _ := proxyWorld(t, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		rw.Header().Set("X-Source", "yes")
		fmt.Fprint(rw, "stream ", r.URL.RequestURI())
	}))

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

func TestProxyServesTheGrantsPlaylist(t *testing.T) {
	_, p, proxyURL, _ := proxyWorld(t, http.NotFoundHandler())
	withList, revoke := p.Grant([]byte("#EXTM3U\n"))
	code, body, h := get(t, viaProxy(withList), PlaylistURL)
	if code != 200 || body != "#EXTM3U\n" || h.Get("Content-Type") != "application/vnd.apple.mpegurl" {
		t.Errorf("got %d %q %v", code, body, h)
	}
	if code, body, _ := get(t, viaProxy(withList), "http://playlist.fibre-recorder.invalid:80/master.m3u8"); code != 200 || body != "#EXTM3U\n" {
		t.Errorf("with the port, as ffmpeg asks: %d", code)
	}
	for _, other := range []string{"/other", ":8080/master.m3u8"} {
		if code, _, _ := get(t, viaProxy(withList), "http://playlist.fibre-recorder.invalid"+other); code != 404 {
			t.Errorf("%s: %d", other, code)
		}
	}
	if code, _, _ := get(t, viaProxy(proxyURL), PlaylistURL); code != 404 {
		t.Errorf("a grant without a playlist: %d", code)
	}
	revoke()
	if code, _, _ := get(t, viaProxy(withList), PlaylistURL); code != 407 {
		t.Errorf("after revoke: %d", code)
	}
}

func TestProxyWantsAGrant(t *testing.T) {
	w, _, proxyURL, revoke := proxyWorld(t, http.HandlerFunc(hello))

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
	w, _, proxyURL, _ := proxyWorld(t, http.HandlerFunc(hello))
	w.name("rebind.example", "203.0.113.5", "127.0.0.1")
	w.own = []netip.Addr{netip.MustParseAddr("192.168.1.10")}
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
	w, _, proxyURL, _ := proxyWorld(t, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		http.Redirect(rw, r, "http://127.0.0.1/secret", http.StatusFound)
	}))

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
	_, p, proxyURL, _ := proxyWorld(t, http.HandlerFunc(hello))

	for head, want := range map[string]int{
		"POST http://tv.example/ HTTP/1.1\r\nHost: tv.example\r\nContent-Length: 0":                    http.StatusMethodNotAllowed,
		"GET /x HTTP/1.1\r\nHost: tv.example":                                                          http.StatusBadRequest, // origin form: not for a proxy
		"GET http://tv.example/ HTTP/1.1\r\nHost: tv.example\r\nConnection: Upgrade\r\nUpgrade: other": http.StatusBadRequest,
		"GET http://tv.example/ HTTP/1.1\r\nHost: tv.example\r\nContent-Length: 5":                     http.StatusBadRequest, // a body
		"CONNECT /x HTTP/1.1\r\nHost: tv.example:443":                                                  http.StatusBadRequest, // not host:port
	} {
		if resp, _ := raw(t, p, proxyURL, head, ""); resp.StatusCode != want {
			t.Errorf("%q: %d, want %d", head, resp.StatusCode, want)
		}
	}
}

func TestProxyTunnels(t *testing.T) {
	w, p, proxyURL, revoke := proxyWorld(t, http.HandlerFunc(hello))

	// The request through the tunnel comes right after the CONNECT, as a TLS
	// hello would.
	resp, br := raw(t, p, proxyURL, "CONNECT tv.example:443 HTTP/1.1\r\nHost: tv.example:443",
		"GET /through HTTP/1.1\r\nHost: tv.example\r\nUser-Agent: tunnel\r\n\r\n")
	if resp.StatusCode != 200 {
		t.Fatalf("CONNECT: %d", resp.StatusCode)
	}
	resp, err := http.ReadResponse(br, nil)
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
	wantClosed(t, br, "after revoke")
}

func TestProxyTunnelKeepsThePolicy(t *testing.T) {
	w, p, proxyURL, _ := proxyWorld(t, http.HandlerFunc(hello))

	if resp, _ := raw(t, p, proxyURL, "CONNECT 127.0.0.1:22 HTTP/1.1\r\nHost: 127.0.0.1:22", ""); resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("CONNECT to loopback: %d, want 502", resp.StatusCode)
	}
	if len(w.dialed) != 0 {
		t.Errorf("dialed %v", w.dialed)
	}
}

func TestProxyClose(t *testing.T) {
	_, p, proxyURL, revoke := proxyWorld(t, http.HandlerFunc(hello))
	resp, br := raw(t, p, proxyURL, "CONNECT tv.example:443 HTTP/1.1\r\nHost: tv.example:443", "")
	if resp.StatusCode != 200 {
		t.Fatalf("CONNECT: %d", resp.StatusCode)
	}

	p.Close()
	wantClosed(t, br, "after Close")
	revoke() // after Close: harmless
	if _, err := net.Dial("tcp", p.ln.Addr().String()); err == nil {
		t.Error("the proxy still listens after Close")
	}
}

// wantClosed fails unless the proxy closes the connection: a read that
// only times out means it's still open.
func wantClosed(t *testing.T, br *bufio.Reader, when string) {
	t.Helper()
	_, err := br.ReadByte()
	var ne net.Error
	if err == nil || errors.As(err, &ne) && ne.Timeout() {
		t.Errorf("the tunnel is still open %s: %v", when, err)
	}
}
