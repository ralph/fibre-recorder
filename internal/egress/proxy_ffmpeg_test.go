package egress_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"fibre-recorder/internal/egress"
	"fibre-recorder/internal/testutil/streams"
)

// TestProxyWithFFmpeg has ffmpeg itself read sources through the proxy:
// plain HTTP, HTTPS through CONNECT, a live TS without a length, an HLS
// playlist with several segments (one connection, one 407 each), and a
// source the policy refuses. ffmpeg finds the proxy in its environment,
// where other users can't read it, and nothing else there.
func TestProxyWithFFmpeg(t *testing.T) {
	streams.NeedFFmpeg(t)
	ts := streams.Media{Length: 2 * time.Second}.TS(t)
	const playlist = "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-PLAYLIST-TYPE:VOD\n" +
		"#EXTINF:2,\n/a.ts\n#EXTINF:2,\n/a.ts?2\n#EXTINF:2,\nhttp://tv.example/a.ts?3\n#EXT-X-ENDLIST\n"
	mux := http.NewServeMux()
	mux.HandleFunc("/a.ts", func(w http.ResponseWriter, r *http.Request) { w.Write(ts) })
	mux.HandleFunc("/live.ts", func(w http.ResponseWriter, r *http.Request) {
		// In pieces, flushed, no length: as a TS source sends it.
		rc := http.NewResponseController(w)
		for rest := ts; len(rest) > 0; {
			n := min(len(rest), 188*100)
			w.Write(rest[:n])
			rc.Flush()
			rest = rest[n:]
			time.Sleep(5 * time.Millisecond)
		}
	})
	mux.HandleFunc("/a.m3u8", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, playlist) })
	plain := httptest.NewServer(mux)
	defer plain.Close()
	tls := httptest.NewTLSServer(mux)
	defer tls.Close()

	c := egress.New(egress.Options{
		AllowPrivate: func() bool { return true },
		Lookup: func(_ context.Context, host string) ([]netip.Addr, error) {
			if host == "tv.example" {
				return []netip.Addr{netip.MustParseAddr("203.0.113.5")}, nil
			}
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		},
		Dial: func(ctx context.Context, network string, addr netip.AddrPort) (net.Conn, error) {
			target := plain.Listener.Addr().String()
			if addr.Port() == 443 {
				target = tls.Listener.Addr().String()
			}
			var d net.Dialer
			return d.DialContext(ctx, network, target)
		},
		OwnAddrs: func() ([]netip.Addr, error) { return nil, nil },
	})
	p, err := c.Proxy()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	read := func(src string) (string, error) {
		proxyURL, revoke := p.Grant(nil)
		defer revoke()
		args := []string{"-hide_banner", "-loglevel", "error", "-nostdin",
			"-protocol_whitelist", "http,https,tls,tcp,httpproxy"}
		if strings.HasPrefix(src, "https:") {
			args = append(args, "-tls_verify", "0") // the test server's certificate isn't for tv.example
		}
		args = append(args, "-i", src, "-map", "0", "-c", "copy", "-f", "null", "-")
		cmd := exec.CommandContext(t.Context(), "ffmpeg", args...)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "http_proxy=" + proxyURL}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	for _, src := range []string{"http://tv.example/a.ts", "https://tv.example/a.ts", "http://tv.example/live.ts", "https://tv.example/live.ts", "http://tv.example/a.m3u8"} {
		if out, err := read(src); err != nil {
			t.Errorf("%s through the proxy: %v\n%s", src, err, out)
		}
	}
	// The proxy refuses it with a 502.
	if out, err := read("http://127.0.0.1:9/a.ts"); err == nil || !strings.Contains(out, "5XX") {
		t.Errorf("loopback through the proxy: %v\n%s", err, out)
	}
}
