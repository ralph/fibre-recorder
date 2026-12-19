package egress

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ralph/fibre-recorder/internal/logging"
)

// Size caps for Request.Limit (decision 24f).
const (
	MaxPlaylist    = 20_000_000  // M3U playlist
	MaxGuide       = 200_000_000 // XMLTV guide, uncompressed (see LimitReader for .xml.gz)
	MaxHLSPlaylist = 2_000_000   // HLS master or media playlist
	MaxSegment     = 100_000_000 // one HLS segment
	NoLimit        = -1          // a stream: a TS source has no end
)

// Timeouts (decision 24e). A fetch is bounded by the caller's context; a
// stream has no overall limit, so its reader watches for stalls (F5).
const (
	dialTimeout     = 10 * time.Second
	fallbackDelay   = 300 * time.Millisecond // the next address starts if the last hasn't connected (RFC 8305)
	tlsTimeout      = 10 * time.Second
	headerTimeout   = 20 * time.Second
	idleConnTimeout = 90 * time.Second
	maxRedirects    = 5
	setupTimeout    = 30 * time.Second // from Fetch to the final response's headers, redirects included
)

// Options configure a Client. Lookup, Dial and OwnAddrs are test seams.
type Options struct {
	// AllowPrivate reports the live sources.allow_private setting. Required:
	// the one switch that tightens the policy must not fail open.
	AllowPrivate func() bool
	// UserAgent is sent unless a Request sets its own.
	UserAgent string
	// Lookup resolves a host name; nil uses the system resolver.
	Lookup func(ctx context.Context, host string) ([]netip.Addr, error)
	// Dial connects to an address that passed the policy; nil uses net.Dialer.
	Dial func(ctx context.Context, network string, addr netip.AddrPort) (net.Conn, error)
	// OwnAddrs lists the recorder's own addresses, unmapped; nil reads the interfaces.
	OwnAddrs func() ([]netip.Addr, error)
}

// Client fetches playlists, guides, segments and streams. Make one per
// process: it holds the connection pool.
type Client struct {
	opts         Options
	http         *http.Client
	setupTimeout time.Duration // setupTimeout; tests shorten it
}

// New returns a Client.
func New(o Options) *Client {
	if o.AllowPrivate == nil {
		panic("egress: Options.AllowPrivate is required")
	}
	if o.Lookup == nil {
		o.Lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	if o.Dial == nil {
		d := &net.Dialer{Timeout: dialTimeout}
		o.Dial = func(ctx context.Context, network string, addr netip.AddrPort) (net.Conn, error) {
			return d.DialContext(ctx, network, addr.String())
		}
	}
	if o.OwnAddrs == nil {
		o.OwnAddrs = interfaceAddrs
	}
	c := &Client{opts: o, setupTimeout: setupTimeout}
	newTransport := func(allowPrivate bool) *http.Transport {
		// Speaks http and https only, also for redirects.
		return &http.Transport{
			Proxy: nil, // a proxy would connect for us, past the policy
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return c.dial(ctx, network, addr, allowPrivate)
			},
			TLSHandshakeTimeout:   tlsTimeout,
			ResponseHeaderTimeout: headerTimeout,
			IdleConnTimeout:       idleConnTimeout,
			MaxIdleConnsPerHost:   4,
			ForceAttemptHTTP2:     true,
		}
	}
	c.http = &http.Client{
		Transport: &pools{
			allowPrivate: o.AllowPrivate,
			private:      newTransport(true),
			public:       newTransport(false),
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return fmt.Errorf("more than %d redirects", maxRedirects)
			}
			// The previous URL may carry a token: the next host doesn't get it.
			req.Header.Del("Referer")
			if prev := via[len(via)-1].URL; req.URL.Scheme != prev.Scheme || req.URL.Host != prev.Host {
				req.Header.Del("Authorization")
				req.Header.Del("Cookie")
			}
			return nil
		},
	}
	return c
}

// pools keeps connections made with private addresses allowed apart from
// public-only ones and picks per request, redirect hops included: switching
// sources.allow_private off never reuses a connection to a LAN address.
type pools struct {
	allowPrivate    func() bool
	private, public *http.Transport
}

func (p *pools) RoundTrip(req *http.Request) (*http.Response, error) {
	if p.allowPrivate() {
		return p.private.RoundTrip(req)
	}
	return p.public.RoundTrip(req)
}

// dial resolves addr's host and connects to an address the policy allows.
// It runs for every new connection, redirects included, so a name that
// resolves differently later (DNS rebinding) is checked again.
func (c *Client) dial(ctx context.Context, network, addr string, allowPrivate bool) (net.Conn, error) {
	// The transport may keep dialing after the request gave up: bound the
	// lookup and the whole race too.
	ctx, cancel := context.WithTimeout(ctx, c.setupTimeout)
	defer cancel()
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return nil, fmt.Errorf("bad port %q", portStr)
	}
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{ip}
	} else if ips, err = c.opts.Lookup(ctx, host); err != nil {
		return nil, err
	}
	own, err := c.opts.OwnAddrs()
	if err != nil {
		return nil, fmt.Errorf("list own addresses: %w", err)
	}
	var allowed []netip.AddrPort
	var refused error
	for _, ip := range ips {
		ip = ip.Unmap().WithZone("") // a zoned address would only be link-local: blocked anyway
		if err := check(ip, allowPrivate, own); err != nil {
			refused = cmp.Or(refused, err)
			continue
		}
		allowed = append(allowed, netip.AddrPortFrom(ip, uint16(port)))
	}
	if len(allowed) == 0 {
		return nil, cmp.Or(refused, fmt.Errorf("no address for %s", host))
	}
	return c.race(ctx, network, interleave(allowed))
}

// race dials addrs in turn, starting the next one fallbackDelay after the
// last (or as soon as it fails), and keeps the first connection: a dead IPv6
// route costs 300 ms, not a full dial timeout (Happy Eyeballs, RFC 8305).
func (c *Client) race(ctx context.Context, network string, addrs []netip.AddrPort) (net.Conn, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // stops the others; a late winner closes its connection
	type result struct {
		conn net.Conn
		err  error
	}
	results := make(chan result)
	next, pending := 0, 0
	start := func() {
		a := addrs[next]
		next++
		pending++
		go func() {
			conn, err := c.opts.Dial(ctx, network, a)
			select {
			case results <- result{conn, err}:
			case <-ctx.Done():
				if conn != nil {
					conn.Close()
				}
			}
		}()
	}
	start()
	timer := time.NewTimer(fallbackDelay)
	defer timer.Stop()
	var firstErr error
	for pending > 0 {
		select {
		case r := <-results:
			pending--
			if r.err == nil {
				return r.conn, nil
			}
			firstErr = cmp.Or(firstErr, r.err)
			if next < len(addrs) {
				start()
				timer.Reset(fallbackDelay)
			}
		case <-timer.C:
			if next < len(addrs) {
				start()
				timer.Reset(fallbackDelay)
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, firstErr
}

// interleave alternates address families, starting with the resolver's
// first choice, so a dead family costs one fallback delay.
func interleave(addrs []netip.AddrPort) []netip.AddrPort {
	var first, other []netip.AddrPort
	for _, a := range addrs {
		if a.Addr().Is4() == addrs[0].Addr().Is4() {
			first = append(first, a)
		} else {
			other = append(other, a)
		}
	}
	out := make([]netip.AddrPort, 0, len(addrs))
	for i := range max(len(first), len(other)) {
		if i < len(first) {
			out = append(out, first[i])
		}
		if i < len(other) {
			out = append(out, other[i])
		}
	}
	return out
}

func interfaceAddrs() ([]netip.Addr, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			if ip, ok := netip.AddrFromSlice(n.IP); ok {
				out = append(out, ip.Unmap())
			}
		}
	}
	return out, nil
}

// Request is one GET.
type Request struct {
	URL string
	// Limit caps the body: one of the Max* sizes, or NoLimit for a stream.
	// Zero is refused, so no fetch is uncapped by accident.
	Limit int64
	// Header is sent too, e.g. Range or a playlist's own User-Agent.
	// Accept-Encoding is dropped: the transport's own gzip handling keeps
	// the cap on the decompressed size.
	Header http.Header
}

// Response is a 2xx answer.
type Response struct {
	// Body is capped at the Request's Limit; read errors are *Error.
	Body io.ReadCloser
	// URL is where the body came from, after redirects: resolve relative
	// URIs (HLS) against it. It may hold credentials: never log it.
	URL    *url.URL
	Status int
	Header http.Header
}

// Error is a failed fetch. It carries the redacted URL only: Go's
// *url.Error would quote the full address, credentials and all.
type Error struct {
	URL string // redacted: scheme and host
	Err error
}

func (e *Error) Error() string { return "fetch " + e.URL + ": " + e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

// StatusError is a response with a status other than 2xx.
type StatusError struct{ Code int }

func (e *StatusError) Error() string {
	return fmt.Sprintf("server answered %d %s", e.Code, http.StatusText(e.Code))
}

// ErrTooLarge is a body over its cap.
var ErrTooLarge = errors.New("response is larger than allowed")

// Fetch sends req. Errors, also from reading the body, are *Error.
func (c *Client) Fetch(ctx context.Context, req Request) (*Response, error) {
	if req.Limit == 0 {
		panic("egress: Request.Limit is zero; use a Max* size, or NoLimit for a stream")
	}
	redacted := logging.RedactURL(req.URL)
	// Until the final response's headers arrive (lookups, dials, redirects
	// and the bodies Go drains from them), setupTimeout applies even to a
	// stream, whose own context has no deadline. Closing the body ends ctx.
	ctx, cancel := context.WithCancel(ctx)
	setup := time.AfterFunc(c.setupTimeout, cancel)
	ok := false
	defer func() {
		if !ok {
			cancel()
		}
	}()
	hr, err := http.NewRequestWithContext(ctx, http.MethodGet, req.URL, nil)
	if err != nil {
		return nil, wrap(redacted, err)
	}
	maps.Copy(hr.Header, req.Header)
	hr.Header.Del("Accept-Encoding")
	if hr.Header.Get("User-Agent") == "" && c.opts.UserAgent != "" {
		hr.Header.Set("User-Agent", c.opts.UserAgent)
	}
	resp, err := c.http.Do(hr)
	if err != nil {
		return nil, wrap(redacted, err)
	}
	if !setup.Stop() {
		resp.Body.Close()
		return nil, wrap(redacted, context.DeadlineExceeded)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		resp.Body.Close() // not drained: a server could hold it open
		return nil, wrap(redacted, &StatusError{resp.StatusCode})
	}
	// The transport decodes gzip it asked for. Anything else still encoded
	// (e.g. gzip sent to a Range request) would dodge the size cap's meaning.
	if enc := resp.Header.Get("Content-Encoding"); !resp.Uncompressed && enc != "" && enc != "identity" {
		resp.Body.Close()
		return nil, wrap(redacted, errors.New("unexpected content encoding")) // the value is the server's: never quoted
	}
	var body io.Reader = resp.Body
	if req.Limit != NoLimit {
		if resp.ContentLength > req.Limit {
			resp.Body.Close()
			return nil, wrap(redacted, ErrTooLarge)
		}
		body = LimitReader(body, req.Limit)
	}
	ok = true
	return &Response{
		Body:   &redactingBody{body, closer{resp.Body, cancel}, redacted},
		URL:    resp.Request.URL,
		Status: resp.StatusCode,
		Header: resp.Header,
	}, nil
}

// wrap makes err an *Error, dropping any *url.Error (which quotes the full
// URL) and keeping its cause.
func wrap(redacted string, err error) error {
	var ue *url.Error
	for errors.As(err, &ue) {
		err = ue.Err
	}
	// Go quotes a malformed Location header whole, and it may carry a token.
	if strings.Contains(err.Error(), "failed to parse Location header") {
		err = errors.New("the server sent a malformed redirect")
	}
	// It quotes other malformed headers too, in answers and in trailers.
	var pe textproto.ProtocolError
	var ne net.Error
	if errors.As(err, &pe) || strings.Contains(err.Error(), "transport connection broken") && !errors.As(err, &ne) && !errors.Is(err, io.ErrUnexpectedEOF) {
		err = errors.New("the server sent a malformed answer")
	}
	return &Error{redacted, err}
}

// closer closes the body, then ends the fetch's context.
type closer struct {
	body   io.Closer
	cancel context.CancelFunc
}

func (c closer) Close() error {
	err := c.body.Close()
	c.cancel()
	return err
}

type redactingBody struct {
	r        io.Reader
	c        io.Closer
	redacted string
}

func (b *redactingBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil && err != io.EOF {
		err = wrap(b.redacted, err)
	}
	return n, err
}

func (b *redactingBody) Close() error { return b.c.Close() }

// LimitReader returns r, failing with ErrTooLarge once more than n bytes
// come: a cut-off playlist must never pass as complete. Fetch applies it to
// the body; a guide fetched as .xml.gz needs it again after gunzip (F4).
func LimitReader(r io.Reader, n int64) io.Reader { return &limitReader{r, n} }

type limitReader struct {
	r    io.Reader
	left int64 // -1 once the limit has been passed
}

func (l *limitReader) Read(p []byte) (int, error) {
	if l.left < 0 {
		return 0, ErrTooLarge
	}
	if int64(len(p)) > l.left {
		p = p[:l.left+1] // one byte more than allowed shows an overflow
	}
	n, err := l.r.Read(p)
	if int64(n) > l.left {
		n, l.left = int(l.left), -1
		return n, ErrTooLarge
	}
	l.left -= int64(n)
	return n, err
}
