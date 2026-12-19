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

	"github.com/ralph/fibre-recorder/internal/egress"
	"github.com/ralph/fibre-recorder/internal/testutil/streams"
)

// TestProxyWithFFmpeg has ffmpeg read HLS through the proxy, which it finds
// in its environment, where other users can't read it: segments with
// relative, root-relative and absolute addresses, each request with its own
// 407. ffmpeg speaks plain HTTP only; the proxy makes the requests, and
// refuses a source over HTTPS whose certificate nobody trusts, and one the
// policy doesn't allow.
func TestProxyWithFFmpeg(t *testing.T) {
	streams.NeedFFmpeg(t)
	ts := streams.Media{Length: 2 * time.Second}.TS(t)
	const playlist = "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-PLAYLIST-TYPE:VOD\n" +
		"#EXTINF:2,\na.ts\n#EXTINF:2,\n/live/a.ts?2\n#EXTINF:2,\nhttp://tv.example/live/a.ts?3\n#EXT-X-ENDLIST\n"
	mux := http.NewServeMux()
	mux.HandleFunc("/live/a.ts", func(w http.ResponseWriter, r *http.Request) { w.Write(ts) })
	mux.HandleFunc("/live/a.m3u8", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, playlist) })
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

	read := func(media string) (string, error) {
		proxyURL, revoke := p.Grant([]byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n"+media+"\n"), nil)
		defer revoke()
		cmd := exec.CommandContext(t.Context(), "ffmpeg", "-hide_banner", "-loglevel", "error", "-nostdin",
			"-protocol_whitelist", "http,tcp", "-f", "hls", "-i", egress.PlaylistURL, "-map", "0", "-c", "copy", "-f", "null", "-")
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "http_proxy=" + proxyURL}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := read("http://tv.example/live/a.m3u8"); err != nil {
		t.Errorf("through the proxy: %v\n%s", err, out)
	}
	for _, refused := range []string{"https://tv.example/live/a.m3u8", "http://127.0.0.1:9/live/a.m3u8"} {
		if out, err := read(refused); err == nil || strings.Contains(out, "tv.example") || strings.Contains(out, "127.0.0.1") {
			t.Errorf("%s through the proxy: %v\n%s", refused, err, out)
		}
	}
}
