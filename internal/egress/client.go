package egress

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"time"

	"fibre-recorder/internal/logging"
)

// Size caps (spec §8.3). Guides are streamed, but a runaway one still stops.
const (
	MaxPlaylist    = 20_000_000  // M3U playlist
	MaxGuide       = 200_000_000 // XMLTV guide, after HTTP decompression
	MaxHLSPlaylist = 2_000_000   // HLS master or media playlist
	MaxSegment     = 100_000_000 // one HLS segment
)

// Timeouts. A whole fetch is bounded by the caller's context; a stream has
// no overall limit, so its reader watches for stalls (F5).
const (
	dialTimeout     = 10 * time.Second
	tlsTimeout      = 10 * time.Second
	headerTimeout   = 20 * time.Second
	idleConnTimeout = 90 * time.Second
	maxRedirects    = 5
)

// Options configure a Client. Lookup, Dial and OwnAddrs are test seams.
type Options struct {
	// AllowPrivate reports the live sources.allow_private setting.
	AllowPrivate func() bool
	UserAgent    string
	// Lookup resolves a host name; nil uses the system resolver.
	Lookup func(ctx context.Context, host string) ([]netip.Addr, error)
	// Dial connects to an address that passed the policy; nil uses net.Dialer.
	Dial func(ctx context.Context, network string, addr netip.AddrPort) (net.Conn, error)
	// OwnAddrs lists the recorder's own addresses; nil reads the interfaces.
	OwnAddrs func() ([]netip.Addr, error)
}

// Client fetches playlists, guides and streams.
type Client struct {
	opts Options
	http *http.Client
}

// New returns a Client.
func New(o Options) *Client {
	if o.AllowPrivate == nil {
		o.AllowPrivate = func() bool { return true }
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
	c := &Client{opts: o}
	c.http = &http.Client{
		Transport: &http.Transport{
			Proxy:                 nil, // a proxy would connect for us, past the policy
			DialContext:           c.dial,
			TLSHandshakeTimeout:   tlsTimeout,
			ResponseHeaderTimeout: headerTimeout,
			IdleConnTimeout:       idleConnTimeout,
			MaxIdleConnsPerHost:   4,
			ForceAttemptHTTP2:     true,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return fmt.Errorf("more than %d redirects", maxRedirects)
			}
			return checkScheme(req.URL)
		},
	}
	return c
}

// dial resolves addr's host and connects to the first address the policy
// allows. It runs for every new connection, redirects included, so a name
// that resolves differently later (DNS rebinding) is checked again.
func (c *Client) dial(ctx context.Context, network, addr string) (net.Conn, error) {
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
	allowPrivate := c.opts.AllowPrivate()
	var firstErr error
	for _, ip := range ips {
		if err := check(ip, allowPrivate, own); err != nil {
			firstErr = cmp(firstErr, err)
			continue
		}
		conn, err := c.opts.Dial(ctx, network, netip.AddrPortFrom(ip.Unmap(), uint16(port)))
		if err == nil {
			return conn, nil
		}
		firstErr = cmp(firstErr, err)
	}
	if firstErr == nil {
		firstErr = fmt.Errorf("no address for %s", host)
	}
	return nil, firstErr
}

func cmp(first, err error) error {
	if first != nil {
		return first
	}
	return err
}

func interfaceAddrs() ([]netip.Addr, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			out = append(out, p.Addr())
		}
	}
	return out, nil
}

func checkScheme(u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("scheme %q is not http or https", u.Scheme)
	}
	return nil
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

// ErrTooLarge is a response over its size cap.
var ErrTooLarge = errors.New("response is larger than allowed")

// Get fetches rawURL and returns its body, which fails with ErrTooLarge past
// limit bytes. The caller closes it. Errors are *Error.
func (c *Client) Get(ctx context.Context, rawURL string, limit int64) (io.ReadCloser, error) {
	if limit <= 0 {
		panic("egress: Get needs a positive limit; use Open for streams")
	}
	body, size, err := c.get(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	if size > limit {
		body.Close()
		return nil, &Error{logging.RedactURL(rawURL), ErrTooLarge}
	}
	return &reader{body, limit, logging.RedactURL(rawURL)}, nil
}

// Open starts a stream (a TS source): no size cap and no overall timeout,
// bounded by ctx. Errors, also from reading, are *Error.
func (c *Client) Open(ctx context.Context, rawURL string) (io.ReadCloser, error) {
	body, _, err := c.get(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	return &reader{body, math.MaxInt64, logging.RedactURL(rawURL)}, nil
}

func (c *Client) get(ctx context.Context, rawURL string) (io.ReadCloser, int64, error) {
	redacted := logging.RedactURL(rawURL)
	fail := func(err error) (io.ReadCloser, int64, error) {
		return nil, 0, wrap(redacted, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fail(err)
	}
	if err := checkScheme(req.URL); err != nil {
		return fail(err)
	}
	if c.opts.UserAgent != "" {
		req.Header.Set("User-Agent", c.opts.UserAgent)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fail(err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)) // lets the connection be reused
		resp.Body.Close()
		return fail(&StatusError{resp.StatusCode})
	}
	return resp.Body, resp.ContentLength, nil
}

// wrap makes err an *Error, dropping any *url.Error (which quotes the full
// URL) and keeping its cause.
func wrap(redacted string, err error) error {
	var ue *url.Error
	for errors.As(err, &ue) {
		err = ue.Err
	}
	return &Error{redacted, err}
}

// reader redacts read errors and fails a read past its limit instead of
// truncating silently.
type reader struct {
	r        io.ReadCloser
	left     int64
	redacted string
}

func (r *reader) Read(p []byte) (int, error) {
	if r.left < 0 {
		return 0, &Error{r.redacted, ErrTooLarge}
	}
	if int64(len(p)) > r.left {
		p = p[:r.left+1] // one byte more than allowed shows the overflow
	}
	n, err := r.r.Read(p)
	r.left -= int64(n)
	if r.left < 0 {
		return n + int(r.left), &Error{r.redacted, ErrTooLarge}
	}
	if err != nil && err != io.EOF {
		err = wrap(r.redacted, err)
	}
	return n, err
}

func (r *reader) Close() error { return r.r.Close() }
