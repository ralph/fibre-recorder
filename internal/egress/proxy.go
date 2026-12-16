package egress

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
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
	c   *Client
	ln  net.Listener
	srv *http.Server

	mu     sync.Mutex
	grants map[string]*grant // by Proxy-Authorization value
	closed bool
}

type grant struct {
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	conns  map[net.Conn]struct{} // tunnels, closed on revoke
}

// proxyHeaderTimeout bounds how long ffmpeg may take to send a request's
// headers to the proxy.
const proxyHeaderTimeout = 10 * time.Second

// Proxy starts a proxy on a free port of 127.0.0.1. Close it when the
// process ends.
func (c *Client) Proxy() (*Proxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &Proxy{c: c, ln: ln, grants: map[string]*grant{}}
	p.srv = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: proxyHeaderTimeout,
		IdleTimeout:       idleConnTimeout,
		ErrorLog:          discardLog, // it would quote requests, URLs and all
	}
	go p.srv.Serve(ln)
	return p, nil
}

// Grant gives one ffmpeg process credentials of its own: the URL to pass
// as -http_proxy, and revoke, which ends them and every connection made
// with them. The URL holds a secret: never log it.
func (p *Proxy) Grant() (proxyURL string, revoke func()) {
	secret := make([]byte, 24)
	rand.Read(secret)
	user := "ffmpeg"
	pass := base64.RawURLEncoding.EncodeToString(secret)
	key := "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
	ctx, cancel := context.WithCancel(context.Background())
	g := &grant{ctx: ctx, cancel: cancel, conns: map[net.Conn]struct{}{}}
	p.mu.Lock()
	if p.closed {
		cancel()
	} else {
		p.grants[key] = g
	}
	p.mu.Unlock()
	u := url.URL{Scheme: "http", User: url.UserPassword(user, pass), Host: p.ln.Addr().String()}
	return u.String(), func() {
		p.mu.Lock()
		delete(p.grants, key)
		p.mu.Unlock()
		g.end()
	}
}

// Close stops the proxy and ends every grant.
func (p *Proxy) Close() error {
	p.mu.Lock()
	p.closed = true
	grants := p.grants
	p.grants = map[string]*grant{}
	p.mu.Unlock()
	for _, g := range grants {
		g.end()
	}
	return p.srv.Close()
}

func (g *grant) end() {
	g.cancel()
	g.mu.Lock()
	defer g.mu.Unlock()
	for c := range g.conns {
		c.Close()
	}
	g.conns = nil
}

// track registers a tunnel's connections to be closed on revoke. It
// reports false if the grant has ended meanwhile.
func (g *grant) track(conns ...net.Conn) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.conns == nil {
		return false
	}
	for _, c := range conns {
		g.conns[c] = struct{}{}
	}
	return true
}

func (g *grant) untrack(conns ...net.Conn) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, c := range conns {
		delete(g.conns, c)
	}
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	g := p.grants[r.Header.Get("Proxy-Authorization")]
	p.mu.Unlock()
	if g == nil {
		w.Header().Set("Proxy-Authenticate", `Basic realm="fibre-recorder"`)
		w.WriteHeader(http.StatusProxyAuthRequired)
		return
	}
	if r.Method == http.MethodConnect {
		p.tunnel(w, r, g)
		return
	}
	p.relay(w, r, g)
}

// tunnel connects to r.Host under the policy and pipes bytes both ways.
func (p *Proxy) tunnel(w http.ResponseWriter, r *http.Request, g *grant) {
	up, err := p.c.dial(g.ctx, "tcp", r.Host, p.c.opts.AllowPrivate())
	if err != nil {
		w.WriteHeader(http.StatusBadGateway) // no reason: it could name an address
		return
	}
	down, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		up.Close()
		return
	}
	if !g.track(up, down) {
		up.Close()
		down.Close()
		return
	}
	defer func() {
		g.untrack(up, down)
		up.Close()
		down.Close()
	}()
	if _, err := io.WriteString(down, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		// What ffmpeg sent after the CONNECT (its TLS hello) may be
		// buffered already: rw.Reader hands it over first.
		io.Copy(up, rw.Reader)
		closeWrite(up)
		close(done)
	}()
	io.Copy(down, up)
	closeWrite(down)
	<-done
}

// closeWrite half-closes a TCP connection, so the other side sees the end
// of what this side sends but can still finish its own.
func closeWrite(c net.Conn) {
	if tc, ok := c.(interface{ CloseWrite() error }); ok {
		tc.CloseWrite()
	} else {
		c.Close()
	}
}

// relay sends one plain-HTTP request on and streams the answer back.
// Redirects go back to ffmpeg, which follows them through the proxy again.
func (p *Proxy) relay(w http.ResponseWriter, r *http.Request, g *grant) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	// HTTPS comes as CONNECT; anything else isn't for the sources.
	if !r.URL.IsAbs() || r.URL.Scheme != "http" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	out, err := http.NewRequestWithContext(g.ctx, r.Method, r.URL.String(), nil)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	copyHeader(out.Header, r.Header)
	// Without it the transport would ask for gzip and unpack it; ffmpeg
	// gets the bytes as the source sends them.
	if out.Header.Get("Accept-Encoding") == "" {
		out.Header.Set("Accept-Encoding", "identity")
	}
	resp, err := p.c.http.Transport.RoundTrip(out)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	copyHeader(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	io.Copy(flushWriter{w, http.NewResponseController(w)}, resp.Body)
}

// hopByHop are headers for one connection only (RFC 9110, 7.6.1), plus the
// proxy's own.
var hopByHop = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

// copyHeader copies h into dst, without hop-by-hop headers and without
// those its Connection header names.
func copyHeader(dst, h http.Header) {
	skip := map[string]bool{}
	for _, k := range hopByHop {
		skip[k] = true
	}
	for _, v := range h.Values("Connection") {
		for _, name := range strings.Split(v, ",") {
			skip[http.CanonicalHeaderKey(strings.TrimSpace(name))] = true
		}
	}
	for k, vs := range h {
		if !skip[k] {
			dst[k] = append(dst[k], vs...)
		}
	}
}

// flushWriter sends each piece on at once: a live stream must not wait in
// a buffer.
type flushWriter struct {
	w  io.Writer
	rc *http.ResponseController
}

func (f flushWriter) Write(b []byte) (int, error) {
	n, err := f.w.Write(b)
	if err == nil {
		err = f.rc.Flush()
	}
	return n, err
}

// discardLog swallows the server's own error log.
var discardLog = log.New(io.Discard, "", 0)
