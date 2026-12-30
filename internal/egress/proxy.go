package egress

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Proxy lets ffmpeg read an HLS stream under the same rules as the Client
// (decision 42a): a gateway on 127.0.0.1 that makes every request ffmpeg
// asks for with Client.Fetch. So the policy, verified TLS, the redirect
// rules, the size limits and the channel's headers apply to each playlist
// reload and each segment.
//
// ffmpeg never sees a source's address. It reads the playlist of its grant
// at PlaylistURL, and every address in the playlists the proxy hands on is
// one of its own, at a host that doesn't resolve: an opaque number that
// stands for the source's address in the grant. ffmpeg speaks plain HTTP to
// the proxy only; anything else it asks for is refused.
//
// Only holders of a grant get through. ffmpeg sends the credentials in its
// -http_proxy URL after a 407 challenge, so each new request costs one more
// round trip on the loopback interface.
type Proxy struct {
	c   *Client
	ln  net.Listener
	srv *http.Server

	ctx  context.Context // ends with Close, and every grant with it
	stop context.CancelFunc

	mu     sync.Mutex
	grants map[string]*grant // by Proxy-Authorization value
}

// PlaylistURL is where ffmpeg finds the playlist its grant holds. Only the
// proxy answers there and at fetchHost: the names don't resolve.
const PlaylistURL = "http://" + playlistHost + playlistPath

const (
	playlistHost, playlistPath = "playlist.fibre-recorder.invalid", "/master.m3u8"
	fetchHost                  = "fetch.fibre-recorder.invalid"
)

// proxyHeaderTimeout bounds how long ffmpeg may take to send a request's
// headers to the proxy.
const proxyHeaderTimeout = 10 * time.Second

// discardLog swallows the standard library's own error logs: they would
// quote requests, URLs and all.
var discardLog = log.New(io.Discard, "", 0)

// Proxy starts a proxy on a free port of 127.0.0.1. Close it when the
// process ends.
func (c *Client) Proxy() (*Proxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	ctx, stop := context.WithCancel(context.Background())
	p := &Proxy{c: c, ln: ln, ctx: ctx, stop: stop, grants: map[string]*grant{}}
	p.srv = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: proxyHeaderTimeout,
		IdleTimeout:       idleConnTimeout,
		ErrorLog:          discardLog,
	}
	go p.srv.Serve(ln)
	return p, nil
}

// grant is one ffmpeg process's.
type grant struct {
	ctx    context.Context // ends on revoke
	header http.Header     // the channel's User-Agent and Referer
	master []byte          // served at PlaylistURL, with addresses of the proxy

	mu      sync.Mutex
	ids     map[string]int // by the source's address
	targets []target       // by id
}

// target is an address of the source that ffmpeg may ask for.
type target struct {
	url      string
	playlist bool // a playlist, which the proxy rewrites; else media
}

// Grant gives one ffmpeg process credentials of its own: the URL to pass
// as -http_proxy, and revoke, which ends them and every request made with
// them. The URL holds a secret: never log it. master is an HLS master
// playlist with absolute addresses, served to the process at PlaylistURL;
// header goes with every request for it.
func (p *Proxy) Grant(master []byte, header http.Header) (proxyURL string, revoke func()) {
	user, pass := "ffmpeg", rand.Text()
	key := "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
	ctx, cancel := context.WithCancel(p.ctx)
	g := &grant{ctx: ctx, header: header.Clone(), ids: map[string]int{}}
	g.master = g.rewrite(master, nil)
	p.mu.Lock()
	p.grants[key] = g
	p.mu.Unlock()
	u := url.URL{Scheme: "http", User: url.UserPassword(user, pass), Host: p.ln.Addr().String()}
	return u.String(), func() {
		p.mu.Lock()
		delete(p.grants, key)
		p.mu.Unlock()
		cancel()
	}
}

// Close stops the proxy and ends every grant.
func (p *Proxy) Close() error {
	p.stop()
	// Serve may not have started yet; then the server doesn't know the
	// listener, and would only close it once it starts.
	p.ln.Close()
	return p.srv.Close()
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	g := p.grants[r.Header.Get("Proxy-Authorization")]
	p.mu.Unlock()
	if g == nil || g.ctx.Err() != nil {
		w.Header().Set("Proxy-Authenticate", `Basic realm="fibre-recorder"`)
		w.WriteHeader(http.StatusProxyAuthRequired)
		return
	}
	// Ends when ffmpeg goes away or the grant does.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(g.ctx, cancel)()
	host := r.URL.Hostname()
	switch {
	case r.ContentLength != 0 || len(r.TransferEncoding) > 0:
		// Nothing for the sources has a body; don't wait for one.
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusBadRequest)
	case r.Method != http.MethodGet && r.Method != http.MethodHead:
		w.WriteHeader(http.StatusMethodNotAllowed) // CONNECT too: ffmpeg gets no tunnel
	case r.URL.Scheme != "http" || r.URL.Port() != "80" && r.URL.Port() != "" || host != playlistHost && host != fetchHost:
		w.WriteHeader(http.StatusBadRequest) // only the proxy's own addresses
	case host == playlistHost:
		if r.URL.Path != playlistPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		servePlaylist(w, g.master)
	default:
		t, ok := g.target(r.URL.Path)
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		p.fetch(ctx, w, r, g, t)
	}
}

func servePlaylist(w http.ResponseWriter, b []byte) {
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.Write(b)
}

// fetch gets what t is for ffmpeg: a playlist, rewritten, or media as it
// comes, byte ranges and all.
func (p *Proxy) fetch(ctx context.Context, w http.ResponseWriter, r *http.Request, g *grant, t target) {
	header := g.header.Clone()
	if header == nil {
		header = http.Header{}
	}
	limit := int64(MaxSegment)
	if t.playlist {
		limit = MaxHLSPlaylist
	} else if rng := r.Header.Get("Range"); rng != "" {
		header.Set("Range", rng)
	}
	resp, err := p.c.Fetch(ctx, Request{URL: t.url, Limit: limit, Header: header})
	if err != nil {
		w.WriteHeader(failed(err))
		return
	}
	defer resp.Body.Close()
	if t.playlist {
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			w.WriteHeader(failed(err))
			return
		}
		if !bytes.HasPrefix(bytes.TrimLeft(b, "\xef\xbb\xbf \t\r\n"), []byte("#EXTM3U")) {
			w.WriteHeader(http.StatusBadGateway) // not a playlist
			return
		}
		servePlaylist(w, g.rewrite(b, resp.URL))
		return
	}
	for _, k := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges"} {
		if v := resp.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	w.WriteHeader(resp.Status)
	io.Copy(w, resp.Body)
}

// failed is the status ffmpeg gets for a fetch that failed: the source's
// own, or 502. No reason: it could name an address.
func failed(err error) int {
	var se *StatusError
	if errors.As(err, &se) && se.Code >= 400 && se.Code <= 599 {
		return se.Code
	}
	return http.StatusBadGateway
}

// uriAttr is a URI attribute of a playlist tag.
var uriAttr = regexp.MustCompile(`([:,]URI=)"([^"]*)"`)

// rewrite puts the proxy's own addresses into a playlist that came from
// base, or has absolute addresses if base is nil. An address it can't make
// sense of becomes one that the proxy doesn't know.
func (g *grant) rewrite(b []byte, base *url.URL) []byte {
	lines := strings.Split(string(b), "\n")
	variant := false // the next address is a variant's playlist
	for i, line := range lines {
		line = strings.TrimSpace(line)
		switch {
		case line == "":
		case strings.HasPrefix(line, "#"):
			variant = strings.HasPrefix(line, "#EXT-X-STREAM-INF:")
			if !strings.Contains(line, `URI="`) { // most lines: the regexp costs more than all the rest
				lines[i] = line
				continue
			}
			// Rendition and I-frame playlists are playlists; the rest (the
			// init section, keys, parts) is media.
			playlist := strings.HasPrefix(line, "#EXT-X-MEDIA:") || strings.HasPrefix(line, "#EXT-X-I-FRAME-STREAM-INF:") ||
				strings.HasPrefix(line, "#EXT-X-RENDITION-REPORT:")
			lines[i] = uriAttr.ReplaceAllStringFunc(line, func(m string) string {
				s := uriAttr.FindStringSubmatch(m)
				return s[1] + `"` + g.local(base, s[2], playlist) + `"`
			})
		default:
			lines[i] = g.local(base, line, variant)
			variant = false
		}
	}
	return []byte(strings.Join(lines, "\n"))
}

// local is the proxy's address for ref, which is relative to base.
func (g *grant) local(base *url.URL, ref string, playlist bool) string {
	u, err := url.Parse(ref)
	if err == nil && base != nil {
		u = base.ResolveReference(u)
	}
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return "http://" + fetchHost + "/unknown"
	}
	u.Fragment = ""
	abs := u.String()
	g.mu.Lock()
	id, ok := g.ids[abs]
	if !ok {
		id = len(g.targets)
		g.ids[abs] = id
		g.targets = append(g.targets, target{abs, playlist})
	}
	g.mu.Unlock()
	// ffmpeg looks at the extension: it keeps the source's.
	ext := strings.ToLower(path.Ext(u.Path))
	if len(ext) > 6 || strings.ContainsFunc(ext[min(len(ext), 1):], func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') }) {
		ext = ""
	}
	return fmt.Sprintf("http://%s/%d%s", fetchHost, id, ext)
}

// target is what the proxy's address at path stands for.
func (g *grant) target(p string) (target, bool) {
	name := strings.TrimPrefix(p, "/")
	if i := strings.IndexByte(name, '.'); i >= 0 {
		name = name[:i]
	}
	id, err := strconv.Atoi(name)
	g.mu.Lock()
	defer g.mu.Unlock()
	if err != nil || id < 0 || id >= len(g.targets) || strconv.Itoa(id) != name {
		return target{}, false
	}
	return g.targets[id], true
}
