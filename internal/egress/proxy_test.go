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

// proxyWorld is a world whose tv.example is a public address, with a
// proxy.
func proxyWorld(t *testing.T, h http.Handler) (*world, *Proxy) {
	t.Helper()
	w := newWorld(t, h)
	w.name("tv.example", "203.0.113.5")
	p, err := w.client().Proxy()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return w, p
}

// master is a master playlist with one variant at variant.
func master(variant string) []byte {
	return []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n" + variant + "\n")
}

// viaProxy is an HTTP client that goes through the proxy at proxyURL, as
// ffmpeg does.
func viaProxy(proxyURL string) *http.Client {
	u, _ := url.Parse(proxyURL)
	return &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(u), DisableCompression: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func get(t *testing.T, c *http.Client, url string, header ...string) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

// lines are the addresses in a playlist.
func addresses(list string) (out []string) {
	for _, l := range strings.Split(list, "\n") {
		if l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out
}

func TestProxyRewrites(t *testing.T) {
	var seen []*http.Request
	_, p := proxyWorld(t, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Clone(r.Context()))
		switch r.URL.Path {
		case "/live/media.m3u8":
			fmt.Fprint(rw, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MAP:URI=\"init.mp4?token=t\"\n"+
				"#EXTINF:2,\n1.m4s?token=t\r\n#EXTINF:2,\n/other/2.m4s\n#EXTINF:2,\nhttps://cdn.example/3.php?token=t\n"+
				"#EXTINF:2,\nskd://key\n")
		case "/live/1.m4s":
			if r.Header.Get("Range") != "" {
				rw.Header().Set("Content-Range", "bytes 2-4/10")
				rw.WriteHeader(http.StatusPartialContent)
				fmt.Fprint(rw, "cde")
				return
			}
			fmt.Fprint(rw, "abcdefghij")
		default:
			http.NotFound(rw, r)
		}
	}))
	proxyURL, _ := p.Grant(master("http://tv.example/live/media.m3u8?token=t"), http.Header{"User-Agent": {"channel-ua"}, "Referer": {"http://tv.example/"}})
	c := viaProxy(proxyURL)

	code, list, h := get(t, c, PlaylistURL)
	if code != 200 || h.Get("Content-Type") != "application/vnd.apple.mpegurl" || strings.Contains(list, "tv.example") {
		t.Fatalf("master: %d %q %v", code, list, h)
	}
	media := addresses(list)
	if len(media) != 1 || media[0] != "http://fetch.fibre-recorder.invalid/0.m3u8" {
		t.Fatalf("master: %q", list)
	}
	code, list, _ = get(t, c, media[0])
	if code != 200 || strings.Contains(list, "token") || strings.Contains(list, "example") || strings.Contains(list, "\r") {
		t.Fatalf("media: %d %q", code, list)
	}
	if !strings.Contains(list, `#EXT-X-MAP:URI="http://fetch.fibre-recorder.invalid/1.mp4"`) {
		t.Errorf("init section: %q", list)
	}
	want := "[http://fetch.fibre-recorder.invalid/2.m4s http://fetch.fibre-recorder.invalid/3.m4s http://fetch.fibre-recorder.invalid/4.php http://fetch.fibre-recorder.invalid/unknown]"
	if got := fmt.Sprint(addresses(list)); got != want {
		t.Errorf("segments %s", got)
	}
	last := seen[len(seen)-1]
	if last.UserAgent() != "channel-ua" || last.Referer() != "http://tv.example/" || last.URL.RawQuery != "token=t" || last.Header.Get("Proxy-Authorization") != "" {
		t.Errorf("the source saw %v %v", last.URL, last.Header)
	}

	if code, body, _ := get(t, c, "http://fetch.fibre-recorder.invalid/2.m4s"); code != 200 || body != "abcdefghij" {
		t.Errorf("segment: %d %q", code, body)
	}
	if code, body, h := get(t, c, "http://fetch.fibre-recorder.invalid:80/2.m4s", "Range", "bytes=2-4"); code != 206 || body != "cde" || h.Get("Content-Range") != "bytes 2-4/10" {
		t.Errorf("byte range: %d %q %v", code, body, h)
	}
	if code, _, _ := get(t, c, "http://fetch.fibre-recorder.invalid/3.m4s"); code != 404 {
		t.Errorf("the source's 404: %d", code)
	}
	for _, unknown := range []string{"/99.ts", "/unknown", "/02.m4s", "/-1"} {
		if code, _, _ := get(t, c, "http://fetch.fibre-recorder.invalid"+unknown); code != 404 {
			t.Errorf("%s: %d", unknown, code)
		}
	}
}

// Another grant's numbers mean nothing.
func TestProxyGrantsAreApart(t *testing.T) {
	_, p := proxyWorld(t, http.HandlerFunc(hello))
	a, _ := p.Grant(master("http://tv.example/a.m3u8"), nil)
	b, _ := p.Grant([]byte("#EXTM3U\n"), nil)
	get(t, viaProxy(a), PlaylistURL)
	if code, _, _ := get(t, viaProxy(b), "http://fetch.fibre-recorder.invalid/0.m3u8"); code != 404 {
		t.Errorf("another grant's address: %d", code)
	}
}

func TestProxyWantsAGrant(t *testing.T) {
	w, p := proxyWorld(t, http.HandlerFunc(hello))
	proxyURL, revoke := p.Grant(master("http://tv.example/a.m3u8"), nil)

	u, _ := url.Parse(proxyURL)
	for name, cred := range map[string]*url.Userinfo{
		"none":           nil,
		"wrong password": url.UserPassword(u.User.Username(), "guess"),
	} {
		bad := *u
		bad.User = cred
		code, _, h := get(t, viaProxy(bad.String()), "http://fetch.fibre-recorder.invalid/0.m3u8")
		if code != http.StatusProxyAuthRequired || !strings.HasPrefix(h.Get("Proxy-Authenticate"), "Basic") {
			t.Errorf("%s: got %d %v, want 407 with a challenge", name, code, h)
		}
	}
	if len(w.dialed) != 0 {
		t.Errorf("dialed %v without a grant", w.dialed)
	}
	revoke()
	if code, _, _ := get(t, viaProxy(proxyURL), PlaylistURL); code != http.StatusProxyAuthRequired {
		t.Errorf("after revoke: %d, want 407", code)
	}
}

func TestProxyKeepsThePolicy(t *testing.T) {
	w, p := proxyWorld(t, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(rw, r, "http://127.0.0.1/secret", http.StatusFound)
		case "/big.m3u8":
			fmt.Fprint(rw, "#EXTM3U\n"+strings.Repeat("#", MaxHLSPlaylist))
		case "/notlist.m3u8":
			fmt.Fprint(rw, "<html>")
		default:
			fmt.Fprint(rw, "#EXTM3U\n")
		}
	}))
	w.name("rebind.example", "203.0.113.5", "127.0.0.1")
	w.own = []netip.Addr{netip.MustParseAddr("192.168.1.10")}
	list := "#EXTM3U\n"
	for _, target := range []string{
		"http://127.0.0.1/a.m3u8",       // loopback
		"http://169.254.169.254/a.m3u8", // metadata
		"http://192.168.1.10/a.m3u8",    // the recorder itself
		"http://tv.example/redirect",    // to loopback
		"http://tv.example/big.m3u8",    // over the limit
		"http://tv.example/notlist.m3u8",
		"https://tv.example/a.m3u8", // a certificate nobody trusts
		"http://rebind.example/a.m3u8",
		"http://rebind.example/b.m3u8",
	} {
		list += "#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"a\",URI=\"" + target + "\"\n"
	}
	proxyURL, _ := p.Grant([]byte(list), nil)
	c := viaProxy(proxyURL)
	get(t, c, PlaylistURL)
	for i, want := range []int{502, 502, 502, 502, 502, 502, 502, 200, 502} {
		if i == 8 {
			w.srv.CloseClientConnections() // a new connection resolves again, and meets loopback
		}
		if code, _, _ := get(t, c, fmt.Sprintf("http://fetch.fibre-recorder.invalid/%d.m3u8", i)); code != want {
			t.Errorf("target %d: %d, want %d", i, code, want)
		}
	}
	for _, d := range w.dialed {
		if d.Addr().IsLoopback() || d.Addr().IsLinkLocalUnicast() || d.Addr().String() == "192.168.1.10" {
			t.Errorf("dialed %v", d)
		}
	}
}

func TestProxyRefusesOtherRequests(t *testing.T) {
	w, p := proxyWorld(t, http.HandlerFunc(hello))
	proxyURL, _ := p.Grant(master("http://tv.example/a.m3u8"), nil)

	for head, want := range map[string]int{
		"GET http://tv.example/ HTTP/1.1\r\nHost: tv.example":                                                                 http.StatusBadRequest, // not the proxy's own address
		"GET https://fetch.fibre-recorder.invalid/0.m3u8 HTTP/1.1\r\nHost: fetch.fibre-recorder.invalid":                      http.StatusBadRequest,
		"GET http://fetch.fibre-recorder.invalid:8080/0.m3u8 HTTP/1.1\r\nHost: fetch.fibre-recorder.invalid":                  http.StatusBadRequest,
		"GET /x HTTP/1.1\r\nHost: fetch.fibre-recorder.invalid":                                                               http.StatusBadRequest, // origin form
		"POST http://fetch.fibre-recorder.invalid/0.m3u8 HTTP/1.1\r\nHost: fetch.fibre-recorder.invalid\r\nContent-Length: 0": http.StatusMethodNotAllowed,
		"GET http://fetch.fibre-recorder.invalid/0.m3u8 HTTP/1.1\r\nHost: fetch.fibre-recorder.invalid\r\nContent-Length: 5":  http.StatusBadRequest, // a body
		"CONNECT tv.example:443 HTTP/1.1\r\nHost: tv.example:443":                                                             http.StatusMethodNotAllowed,
		"GET http://playlist.fibre-recorder.invalid/other HTTP/1.1\r\nHost: playlist.fibre-recorder.invalid":                  http.StatusNotFound,
	} {
		if resp, _ := raw(t, p, proxyURL, head, ""); resp.StatusCode != want {
			t.Errorf("%q: %d, want %d", head, resp.StatusCode, want)
		}
	}
	if len(w.dialed) != 0 {
		t.Errorf("dialed %v", w.dialed)
	}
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

func TestProxyClose(t *testing.T) {
	_, p := proxyWorld(t, http.HandlerFunc(hello))
	_, revoke := p.Grant(nil, nil)
	p.Close()
	revoke() // after Close: harmless
	if _, err := net.Dial("tcp", p.ln.Addr().String()); err == nil {
		t.Error("the proxy still listens after Close")
	}
}
