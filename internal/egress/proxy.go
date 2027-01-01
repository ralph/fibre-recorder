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
	"slices"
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
	unknown                    = "http://" + fetchHost + "/unknown" // no address of the source's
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

	root target // stands for the master playlist, whose addresses stay

	mu      sync.Mutex
	byURL   map[string]*target
	targets map[int]*target // by id
	next    int             // the next id: none is used twice
	size    int             // about how much memory the addresses take
}

// A recording can go on for hours, and some sources give every segment a
// new address each time the playlist is loaded. So a grant knows only the
// addresses in the last versions of each playlist. ffmpeg asks for those
// in the last one it loaded, or the one before.
const (
	keepVersions = 4
	maxAddress   = 8192 // of one address, as in internal/hls
	// maxAddresses is how many a playlist may have, repeated ones too, as
	// each makes the rewritten one longer: a day of 2 s segments is
	// 43,200.
	maxAddresses = 100_000
	// maxHeld is how much memory a grant's addresses may take: fewer old
	// versions are kept then. addressCost is what each takes besides its
	// text.
	maxHeld     = 48 << 20
	addressCost = 200
)

var (
	errTooManyAddresses = errors.New("the playlist has too many addresses")
	errGone             = errors.New("no playlist has this one's address any more")
)

// target is an address of the source that ffmpeg may ask for.
type target struct {
	id       int
	url      string
	playlist bool // a playlist, which the proxy rewrites; else media

	// Under the grant's lock.
	uses     int         // how often versions of playlists have it
	versions [][]*target // what the last versions of this playlist have, oldest first
}

func newGrant(ctx context.Context, header http.Header) *grant {
	return &grant{ctx: ctx, header: header, byURL: map[string]*target{}, targets: map[int]*target{}}
}

// Grant gives one ffmpeg process credentials of its own: the URL to pass
// as -http_proxy, and revoke, which ends them and every request made with
// them. The URL holds a secret: never log it. master is an HLS master
// playlist with absolute addresses, served to the process at PlaylistURL;
// header goes with every request for it. A master with too many addresses
// is served as none.
func (p *Proxy) Grant(master []byte, header http.Header) (proxyURL string, revoke func()) {
	user, pass := "ffmpeg", rand.Text()
	key := "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
	ctx, cancel := context.WithCancel(p.ctx)
	g := newGrant(ctx, header.Clone())
	g.master, _ = g.rewrite(master, nil, &g.root)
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
func (p *Proxy) fetch(ctx context.Context, w http.ResponseWriter, r *http.Request, g *grant, t *target) {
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
		if b, err = g.rewrite(b, resp.URL, t); err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		servePlaylist(w, b)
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
// sense of becomes one that the proxy doesn't know. What it has now
// takes the place of the oldest version of t, the playlist.
func (g *grant) rewrite(b []byte, base *url.URL, t *target) ([]byte, error) {
	lines := strings.Split(string(b), "\n")
	if err := g.rewriteLines(lines, base, t); err != nil {
		return nil, err
	}
	return []byte(strings.Join(lines, "\n")), nil
}

func (g *grant) rewriteLines(lines []string, base *url.URL, t *target) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if t != &g.root && t.uses == 0 { // while it was loaded
		return errGone
	}
	v := &version{g: g, base: base, of: t}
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
				return s[1] + `"` + v.local(s[2], playlist) + `"`
			})
		default:
			lines[i] = v.local(line, variant)
			variant = false
		}
		if v.err != nil {
			g.release(v.has)
			return v.err
		}
	}
	t.versions = append(t.versions, v.has)
	if len(t.versions) > keepVersions {
		g.dropOldest(t)
	}
	return nil
}

// dropOldest forgets the addresses that only the oldest version of a
// playlist has.
func (g *grant) dropOldest(t *target) {
	old := t.versions[0]
	t.versions = slices.Delete(t.versions, 0, 1)
	g.release(old)
}

// release takes back one use of each.
func (g *grant) release(has []*target) {
	for _, t := range has {
		if t.uses--; t.uses > 0 {
			continue
		}
		delete(g.targets, t.id)
		delete(g.byURL, t.url)
		g.size -= len(t.url) + addressCost
		// A playlist nobody can ask for again.
		for len(t.versions) > 0 {
			g.dropOldest(t)
		}
	}
}

// version is a playlist while it's rewritten. The grant is locked.
type version struct {
	g    *grant
	base *url.URL // its own address
	of   *target
	has  []*target // as often as it has them
	err  error
}

// add takes an address into the grant and this version.
func (v *version) add(abs string, playlist bool) int {
	g := v.g
	t := g.byURL[abs]
	if t == nil {
		t = &target{id: g.next, url: abs, playlist: playlist}
		g.next++
		g.byURL[abs], g.targets[t.id] = t, t
		g.size += len(abs) + addressCost
	}
	t.uses++
	v.has = append(v.has, t)
	for g.size > maxHeld && len(v.of.versions) > 0 {
		g.dropOldest(v.of)
	}
	if g.size > maxHeld || len(v.has) > maxAddresses {
		v.err = errTooManyAddresses
	}
	return t.id
}

// local is the proxy's address for ref, which is relative to the playlist.
func (v *version) local(ref string, playlist bool) string {
	u, err := url.Parse(ref)
	if err == nil && v.base != nil {
		u = v.base.ResolveReference(u)
	}
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return unknown
	}
	u.Fragment = ""
	abs := u.String()
	if len(abs) > maxAddress {
		return unknown
	}
	id := v.add(abs, playlist)
	// ffmpeg looks at the extension: it keeps the source's.
	ext := strings.ToLower(path.Ext(u.Path))
	if len(ext) > 6 || strings.ContainsFunc(ext[min(len(ext), 1):], func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') }) {
		ext = ""
	}
	return fmt.Sprintf("http://%s/%d%s", fetchHost, id, ext)
}

// target is what the proxy's address at path stands for.
func (g *grant) target(p string) (*target, bool) {
	name := strings.TrimPrefix(p, "/")
	if i := strings.IndexByte(name, '.'); i >= 0 {
		name = name[:i]
	}
	id, err := strconv.Atoi(name)
	g.mu.Lock()
	defer g.mu.Unlock()
	t := g.targets[id]
	if err != nil || t == nil || strconv.Itoa(id) != name {
		return nil, false
	}
	return t, true
}
