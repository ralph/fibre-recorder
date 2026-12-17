// Package source opens live streams for capture. It reads MPEG-TS over HTTP
// and hands over the packets in order; HLS it hands over to ffmpeg (plan
// "ffmpeg first", step 4) as a master playlist with the variant and audio it
// picked. It reconnects only when asked to: the caller decides how long to
// wait after an error (spec §6.3).
package source

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/egress"
	"fibre-recorder/internal/hls"
)

var (
	// ErrUnsupported is a stream we can't record however often we retry,
	// e.g. an encrypted one.
	ErrUnsupported = errors.New("unsupported stream")
	// ErrNotMedia is an answer that isn't media at all. It's worth a retry:
	// providers answer with a web page while something is wrong.
	ErrNotMedia = errors.New("the server's answer is neither MPEG-TS nor HLS")
	// ErrStalled is a stream that stopped delivering.
	ErrStalled = errors.New("the stream stopped delivering")
)

// stallAfter is how long a stream may deliver nothing.
const stallAfter = 15 * time.Second

// Chunk is a piece of media, or an HLS stream to hand over.
type Chunk struct {
	// Data is whole MPEG-TS packets, as many as the network delivered:
	// buffer writes.
	Data []byte
	// Playlist, if not nil, is an HLS master playlist for ffmpeg to read
	// the stream from: one variant, with the audio rendition picked, all
	// addresses absolute. It comes alone, once per connection, with Header;
	// then the connection has nothing more to say.
	Playlist []byte
	Header   http.Header
	// Boundary means this chunk can't follow the last one in the same run:
	// it's the first of a connection.
	Boundary bool
	// GapUnknown means that something may be missing before it: measure it
	// on the wall clock.
	GapUnknown bool
	// Behind is how far behind its live edge an HLS stream starts: ffmpeg
	// starts three segments back.
	Behind time.Duration
	// HTTPS means ffmpeg needs HTTPS for the playlist handed over.
	HTTPS bool
}

// Source is a live stream. It isn't safe for concurrent use.
type Source interface {
	// Next returns the next chunk and waits for it if it has to. The first
	// call connects. io.EOF means the server ended the stream. After any
	// error, the next call reconnects; don't call again after
	// ErrUnsupported. Cancelling ctx closes the connection.
	Next(ctx context.Context) (Chunk, error)
	// Info describes the stream the last chunk came from.
	Info() Info
	Close() error
}

// Info describes a stream.
type Info struct {
	HLS bool
	// The HLS variant in use, zero where the playlist doesn't say.
	Height    int
	Bandwidth int64
	// SkippedAudio counts the separate audio renditions not recorded.
	SkippedAudio int
}

// Target is where a stream is. The URL is secret.
type Target struct {
	URL    string
	Header http.Header // the channel's own User-Agent and Referer
}

// Options configures New. All but MaxHeight are required.
type Options struct {
	Fetch Fetcher
	Clock clock.Clock
	// Resolve returns the channel's current stream. It's called for every
	// connection, since stream URLs expire. failed means that the last
	// connection delivered nothing, so the URL may be out of date. Errors
	// end up in logs and events: they mustn't contain the URL.
	Resolve func(ctx context.Context, failed bool) (Target, error)
	// MaxHeight limits the HLS variant that's picked; 0 means no limit.
	MaxHeight int
}

// Fetcher is what sources fetch with: *egress.Client.
type Fetcher interface {
	Fetch(ctx context.Context, req egress.Request) (*egress.Response, error)
}

// reader is one connection to a stream.
type reader interface {
	next(ctx context.Context) (Chunk, error)
	close()
}

// Live is a channel's stream.
type Live struct {
	o    Options
	conn reader // nil: the next call connects
	info Info
	// failed means that there has been nothing since the last connect.
	failed bool
	// connected means a connection has delivered before: what follows may
	// have missed something.
	connected bool
	variant   hls.Variant // the HLS variant a new connection stays with; zero: none picked yet
}

var _ Source = (*Live)(nil)

// New returns a channel's stream. The first Next connects to it.
func New(o Options) *Live { return &Live{o: o} }

// Info implements Source.
func (l *Live) Info() Info { return l.info }

// Next implements Source.
func (l *Live) Next(ctx context.Context) (Chunk, error) {
	if l.conn == nil {
		if err := l.connect(ctx); err != nil {
			return Chunk{}, err
		}
	}
	c, err := l.conn.next(ctx)
	switch {
	case err != nil:
		l.Close()
	case c.Playlist == nil:
		// Whether ffmpeg gets media from a playlist handed over, we don't
		// see: after it, the next Resolve hears of a failure.
		l.failed = false
	}
	if err == nil && c.Boundary {
		c.GapUnknown = l.connected
		l.connected = true
	}
	return c, err
}

// Close ends the connection.
func (l *Live) Close() error {
	if l.conn != nil {
		l.conn.close()
		l.conn = nil
	}
	return nil
}

// connect opens the stream with one request, since some providers count
// connections, and looks at what comes back: content types can't be trusted.
func (l *Live) connect(ctx context.Context) error {
	failed := l.failed
	l.failed = true
	target, err := l.o.Resolve(ctx, failed)
	if err != nil {
		return err
	}
	b, err := open(ctx, l.o.Fetch, l.o.Clock, egress.Request{URL: target.URL, Header: target.Header, Limit: egress.NoLimit})
	if err != nil {
		return err
	}
	r := bufio.NewReaderSize(b, maxChunk)
	head, err := b.during(ctx, func() ([]byte, error) { return r.Peek(sniffLen) })
	if err != nil && (err != io.EOF || len(head) == 0) {
		b.Close()
		return noEOF(err)
	}
	if hls.IsPlaylist(head) {
		defer b.Close()
		body, err := b.during(ctx, func() ([]byte, error) {
			return io.ReadAll(egress.LimitReader(r, egress.MaxHLSPlaylist))
		})
		if err != nil {
			return err
		}
		return l.connectHLS(ctx, target.Header, body, b.url)
	}
	if _, ok := tsStart(head); !ok {
		b.Close()
		if bytes.Contains(head, []byte("<MPD")) {
			return fmt.Errorf("%w: MPEG-DASH", ErrUnsupported)
		}
		return ErrNotMedia
	}
	l.conn = &tsReader{l: l, body: b, r: r}
	return nil
}

// parsePlaylist parses an HLS playlist, with unsupported ones as
// ErrUnsupported.
func parsePlaylist(body []byte, base *url.URL) (*hls.Playlist, error) {
	p, err := hls.Parse(bytes.NewReader(body), base)
	if errors.Is(err, hls.ErrUnsupported) || errors.Is(err, hls.ErrTooBig) {
		return nil, fmt.Errorf("%w: %w", ErrUnsupported, err)
	}
	return p, err
}
