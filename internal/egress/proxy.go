package egress

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"time"
)

// Proxy lets ffmpeg reach the sources itself under the same rules as the
// Client (decision 42a): a forward proxy on 127.0.0.1 that dials with the
// Client's policy, for every request, every redirect ffmpeg follows and
// every nested HLS playlist. Plain HTTP is relayed request by request;
// HTTPS comes as CONNECT, so TLS stays between ffmpeg and the source. Go
// relays the bytes and never looks into them.
//
// Only holders of a grant get through. ffmpeg sends the credentials in its
// -http_proxy URL after a 407 challenge, so each new request costs one more
// round trip on the loopback interface.
type Proxy struct {
	c     *Client
	ln    net.Listener
	srv   *http.Server
	relay *httputil.ReverseProxy

	ctx  context.Context // ends with Close, and every grant with it
	stop context.CancelFunc

	mu     sync.Mutex
	grants map[string]grant // by Proxy-Authorization value
}

// grant is one ffmpeg process's.
type grant struct {
	ctx      context.Context // ends on revoke
	playlist []byte          // served at PlaylistURL; nil: none
}

// PlaylistURL is where ffmpeg finds the playlist its grant holds. Only the
// proxy answers there: the name doesn't resolve. So the stream's address
// stays out of ffmpeg's arguments, which other users of the host can read,
// and ffmpeg sends its User-Agent and Referer with every request that
// follows from it.
const PlaylistURL = "http://" + playlistHost + playlistPath

const playlistHost, playlistPath = "playlist.fibre-recorder.invalid", "/master.m3u8"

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
	p := &Proxy{c: c, ln: ln, ctx: ctx, stop: stop, grants: map[string]grant{}}
	p.relay = &httputil.ReverseProxy{
		// The incoming request is in absolute form already: it goes where
		// it says. ServeHTTP has tied its context to the grant.
		Rewrite: func(pr *httputil.ProxyRequest) {
			// Without it the transport would ask for gzip and unpack it;
			// ffmpeg gets the bytes as the source sends them.
			if pr.Out.Header.Get("Accept-Encoding") == "" {
				pr.Out.Header.Set("Accept-Encoding", "identity")
			}
		},
		Transport: c.http.Transport, // the policy's pools, per request
		ErrorLog:  discardLog,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			w.WriteHeader(http.StatusBadGateway) // no reason: it could name an address
		},
		// A live TS answer has no length and is flushed as it comes;
		// playlists and segments with a length go out at their own pace.
	}
	p.srv = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: proxyHeaderTimeout,
		IdleTimeout:       idleConnTimeout,
		ErrorLog:          discardLog,
	}
	go p.srv.Serve(ln)
	return p, nil
}

// UserAgent is what the client sends where a channel has none of its own:
// ffmpeg should too, rather than its own name.
func (p *Proxy) UserAgent() string { return p.c.opts.UserAgent }

// Grant gives one ffmpeg process credentials of its own: the URL to pass
// as -http_proxy, and revoke, which ends them and every connection made
// with them. The URL holds a secret: never log it. playlist, if not nil, is
// served to the process at PlaylistURL.
func (p *Proxy) Grant(playlist []byte) (proxyURL string, revoke func()) {
	user, pass := "ffmpeg", rand.Text()
	key := "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
	ctx, cancel := context.WithCancel(p.ctx)
	p.mu.Lock()
	p.grants[key] = grant{ctx, playlist}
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
	return p.srv.Close()
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	g := p.grants[r.Header.Get("Proxy-Authorization")]
	p.mu.Unlock()
	ctx := g.ctx
	if ctx == nil || ctx.Err() != nil {
		w.Header().Set("Proxy-Authenticate", `Basic realm="fibre-recorder"`)
		w.WriteHeader(http.StatusProxyAuthRequired)
		return
	}
	// Ends when ffmpeg goes away or the grant does.
	rctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(ctx, cancel)()
	switch {
	case r.ContentLength != 0 || len(r.TransferEncoding) > 0:
		// Nothing for the sources has a body; don't wait for one.
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusBadRequest)
	case r.Method == http.MethodConnect:
		if r.URL.Host == "" || r.URL.Path != "" { // only host:port, not a path and a Host header
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		p.tunnel(rctx, w, r.URL.Host)
	case r.Method != http.MethodGet && r.Method != http.MethodHead:
		w.WriteHeader(http.StatusMethodNotAllowed)
	case r.URL.Hostname() == playlistHost:
		// ffmpeg names the port.
		if g.playlist == nil || r.URL.Scheme != "http" || r.URL.Port() != "80" && r.URL.Port() != "" || r.URL.Path != playlistPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(g.playlist))
	case !r.URL.IsAbs() || r.URL.Scheme != "http" || r.Header.Get("Upgrade") != "":
		// HTTPS comes as CONNECT; anything else isn't for the sources.
		w.WriteHeader(http.StatusBadRequest)
	default:
		p.relay.ServeHTTP(w, r.WithContext(rctx))
	}
}

// tunnel connects to host under the policy and pipes bytes both ways
// until either side is done, ffmpeg goes away or the grant ends.
func (p *Proxy) tunnel(ctx context.Context, w http.ResponseWriter, host string) {
	up, err := p.c.dial(ctx, "tcp", host, p.c.opts.AllowPrivate())
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer up.Close()
	down, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer down.Close()
	// Revoking the grant closes both ends; also if it happened meanwhile.
	// The hijacked connection no longer ends ctx by itself.
	defer context.AfterFunc(ctx, func() { up.Close(); down.Close() })()
	if _, err := io.WriteString(down, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	// The first side to finish ends both: a source doesn't wait for a half-
	// closed connection, and neither does ffmpeg.
	done := make(chan struct{}, 2)
	go func() {
		// What ffmpeg sent after the CONNECT (its TLS hello) may be
		// buffered already: rw.Reader hands it over first.
		io.Copy(up, rw.Reader)
		done <- struct{}{}
	}()
	go func() {
		io.Copy(down, up)
		done <- struct{}{}
	}()
	<-done
}
