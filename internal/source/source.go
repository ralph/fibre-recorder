// Package source reads live streams for capture: MPEG-TS over HTTP, and HLS.
// It hands over the media in order, marks where a new run has to start, and
// measures what is missing. It reconnects only when asked to: the caller
// decides how long to wait after an error (spec §6.3).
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
	// errRealign is separate audio that no longer lines up with the video.
	// Reconnecting lines it up again.
	errRealign = errors.New("the separate audio lost its place next to the video")
)

// stallAfter is how long a stream may deliver nothing. HLS gets at least
// three target durations: its media comes in lumps.
const stallAfter = 15 * time.Second

// Track tells a separate audio rendition from everything else.
type Track int

const (
	Main  Track = iota // the stream, or its video if the audio is separate
	Audio              // the separate audio rendition
)

// Chunk is a piece of media.
type Chunk struct {
	Track Track
	// Data is whole MPEG-TS packets, or one whole HLS segment.
	Data []byte
	// Init is the init section that Data needs (fMP4), nil without one. A
	// run starts with the Init of its first chunk on each track.
	Init []byte
	// Boundary means this chunk can't follow the last one in the same run:
	// the stream was reopened, jumped, has a hole, or has a new init
	// section. Only Main chunks carry it. Everything after it, on both
	// tracks, belongs to the new run.
	Boundary bool
	// Time is the media's wall-clock time (HLS EXT-X-PROGRAM-DATE-TIME),
	// zero when the stream doesn't say.
	Time time.Time
	// Duration is the segment's length, zero for MPEG-TS.
	Duration time.Duration
	// Gap is how much media is known to be missing before this chunk. For
	// MPEG-TS it's never known: measure on the wall clock.
	Gap time.Duration
}

// Source is a live stream. It isn't safe for concurrent use.
type Source interface {
	// Next returns the next chunk and waits for it if it has to. io.EOF
	// means the server ended the stream. After any error, the next call
	// reconnects and goes on where the stream left off, as far as the
	// server still has it; don't call again after ErrUnsupported.
	// Cancelling ctx closes the connection.
	Next(ctx context.Context) (Chunk, error)
	Close() error
}

// Target is where a stream is. The URL is secret.
type Target struct {
	URL    string
	Header http.Header // the channel's own User-Agent and Referer
}

// Options configures Open. All but MaxHeight are required.
type Options struct {
	Fetch Fetcher
	Clock clock.Clock
	// Resolve returns the channel's current stream. It's called for every
	// connection, since stream URLs expire.
	Resolve func(ctx context.Context) (Target, error)
	// MaxHeight limits the HLS variant that's picked; 0 means no limit.
	MaxHeight int
}

// Fetcher is what sources fetch with: *egress.Client.
type Fetcher interface {
	Fetch(ctx context.Context, req egress.Request) (*egress.Response, error)
}

// Info describes an open stream.
type Info struct {
	HLS bool
	// Variant is the HLS variant in use, zero for a lone media playlist.
	Variant hls.Variant
	// Audio is the separate audio rendition in use, zero without one.
	Audio hls.Rendition
	// SkippedAudio counts the separate audio renditions not recorded.
	SkippedAudio int
}

// reader is one connection to a stream.
type reader interface {
	next(ctx context.Context) (Chunk, error)
	close()
}

// Live is an open stream.
type Live struct {
	o    Options
	conn reader // nil: the next call connects
	info Info
	// What a new connection continues from.
	pinned  bool     // HLS: info.Variant is settled
	last    position // HLS: the last Main segment handed over
	started bool     // a chunk has been handed over
}

var _ Source = (*Live)(nil)

// Open connects to a stream and finds out what it is.
func Open(ctx context.Context, o Options) (*Live, error) {
	l := &Live{o: o}
	if err := l.connect(ctx); err != nil {
		return nil, err
	}
	return l, nil
}

// Info describes the stream.
func (l *Live) Info() Info { return l.info }

// Next implements Source.
func (l *Live) Next(ctx context.Context) (Chunk, error) {
	if l.conn == nil {
		if err := l.connect(ctx); err != nil {
			return Chunk{}, err
		}
	}
	c, err := l.conn.next(ctx)
	if err != nil {
		l.Close()
		return Chunk{}, err
	}
	if !l.started {
		c.Boundary, l.started = true, true
	}
	return c, nil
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
	target, err := l.o.Resolve(ctx)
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
	l.info = Info{}
	l.conn = &tsReader{body: b, r: r}
	return nil
}

// noEOF turns the end of an answer that should have had something in it
// into an error that can't be taken for the end of the stream.
func noEOF(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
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
