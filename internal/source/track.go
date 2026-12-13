package source

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"time"

	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/egress"
	"fibre-recorder/internal/hls"
	"fibre-recorder/internal/mediatime"
)

const (
	liveStart    = 3                // segments before the live edge to start from (RFC 8216, 6.3.3)
	maxInit      = 4_000_000        // an init section
	fetchTimeout = 60 * time.Second // for a playlist or segment, at least
	attempts     = 3                // per segment
	retryDelay   = time.Second      // between them
	// staleBy is how many segments an old copy of a playlist (a cache that
	// lags) may be behind before we take it for a restarted stream.
	staleBy = 3
)

// position is where a track was, to go on from there after a reconnect.
type position struct {
	valid      bool
	seq        int64     // -1: numbered by another playlist
	start, end time.Time // zero when unknown
	init       []byte
}

// piece is a downloaded segment.
type piece struct {
	hls.Segment
	init, data []byte
	stamp      mediatime.Stamp
	stamped    bool
	gap        time.Duration // missing before it
	jumped     bool          // a discontinuity before it
	restarted  bool          // unknown relation to what came before
}

// track follows one media playlist and downloads its segments in order.
type track struct {
	fetch  Fetcher
	clk    clock.Clock
	header http.Header
	url    string // after redirects: the original may open a new session each time; secret

	list    *hls.Playlist // the last one that had news
	queue   []hls.Segment // from list, not downloaded yet
	seq     int64         // the last one queued
	from    *position     // set while nothing was published yet: begin again
	loaded  time.Time     // when the playlist was last asked for
	changed bool          // whether that brought news
	ended   bool
	err     error // why the last playlist or segment failed

	initMap hls.Map // what init was loaded for
	init    []byte

	// Carried over to the next piece.
	gap               time.Duration
	jumped, restarted bool
}

// target is the target duration, within reason: it paces the reloads.
func (t *track) target() time.Duration {
	return min(max(t.list.Media.Target, time.Second), time.Minute)
}

// patience is how long to wait for news.
func (t *track) patience() time.Duration { return max(stallAfter, 3*t.target()) }

// next downloads the next segment, waiting for it to be published. Missing
// segments are skipped and counted.
func (t *track) next(ctx context.Context) (piece, error) {
	began := t.clk.Now()
	for {
		if len(t.queue) > 0 {
			s := t.queue[0]
			t.queue = t.queue[1:]
			if !s.Gap {
				p, err := t.load(ctx, s)
				if err == nil {
					p.gap, p.jumped, p.restarted = t.gap, t.jumped || s.Discontinuity, t.restarted
					t.gap, t.jumped, t.restarted, t.err = 0, false, false, nil
					return p, nil
				}
				if ctx.Err() != nil || errors.Is(err, ErrUnsupported) {
					return piece{}, err
				}
				t.err = err
			}
			t.gap += s.Duration
			t.jumped = t.jumped || s.Discontinuity
		} else if t.ended {
			return piece{}, io.EOF
		}
		if t.clk.Now().Sub(began) >= t.patience() {
			return piece{}, cmp.Or(t.err, ErrStalled)
		}
		if len(t.queue) == 0 && !t.ended {
			if err := t.reload(ctx); err != nil {
				return piece{}, err
			}
		}
	}
}

// load downloads a segment and the init section it needs.
func (t *track) load(ctx context.Context, s hls.Segment) (piece, error) {
	if s.Encrypted {
		return piece{}, fmt.Errorf("%w: it is encrypted", ErrUnsupported)
	}
	var p piece
	var err error
	for i := range attempts {
		if i > 0 {
			if err := wait(ctx, t.clk, retryDelay); err != nil {
				return piece{}, err
			}
		}
		if p, err = t.loadOnce(ctx, s); err == nil || ctx.Err() != nil || errors.Is(err, ErrUnsupported) {
			break
		}
	}
	return p, err
}

func (t *track) loadOnce(ctx context.Context, s hls.Segment) (piece, error) {
	if s.Map != t.initMap {
		var init []byte
		if s.Map.URI != "" {
			var err error
			if init, err = t.get(ctx, s.Map.URI, s.Map.Range, maxInit); err != nil {
				return piece{}, err
			}
		}
		t.initMap, t.init = s.Map, init
	}
	data, err := t.get(ctx, s.URI, s.Range, egress.MaxSegment)
	if err != nil {
		return piece{}, err
	}
	if data, err = checkSegment(data, t.init != nil); err != nil {
		return piece{}, err
	}
	p := piece{Segment: s, init: t.init, data: data}
	p.stamp, p.stamped = mediatime.First(p.init, p.data)
	return p, nil
}

// checkSegment makes sure a segment is MPEG-TS, cut to whole packets, or
// fMP4 with an init section.
func checkSegment(b []byte, hasInit bool) ([]byte, error) {
	if at, ok := tsStart(b[:min(len(b), sniffLen)]); ok {
		b = b[at:]
		return b[:len(b)/packet*packet], nil
	}
	if len(b) >= 8 {
		switch string(b[4:8]) {
		case "styp", "moof", "sidx", "emsg", "prft", "free":
			if !hasInit {
				return nil, fmt.Errorf("%w: fMP4 segments without an init section", ErrUnsupported)
			}
			return b, nil
		}
		// Bare AAC, MP3 or AC-3, usually after an ID3 tag.
		if string(b[:3]) == "ID3" || b[0] == 0xff && b[1]&0xe0 == 0xe0 || b[0] == 0x0b && b[1] == 0x77 {
			return nil, fmt.Errorf("%w: packed audio segments", ErrUnsupported)
		}
	}
	return nil, errors.New("a segment is neither MPEG-TS nor fMP4")
}

// get downloads a resource, or a range of it.
func (t *track) get(ctx context.Context, uri string, r hls.Range, limit int64) ([]byte, error) {
	u := t.list.URL(uri)
	if u == "" {
		return nil, errors.New("a segment has no http or https URL")
	}
	if r.Length > limit {
		return nil, egress.ErrTooLarge
	}
	header := t.header
	if r.Length > 0 {
		header = maps.Clone(header)
		if header == nil {
			header = http.Header{}
		}
		header.Set("Range", fmt.Sprintf("bytes=%d-%d", r.Offset, r.Offset+r.Length-1))
	}
	data, resp, err := t.download(ctx, egress.Request{URL: u, Header: header, Limit: limit})
	if err != nil || r.Length == 0 {
		return data, err
	}
	if resp.status != http.StatusPartialContent { // the server sent everything
		if r.Offset+r.Length > int64(len(data)) {
			return nil, io.ErrUnexpectedEOF
		}
		data = data[r.Offset:]
	} else if int64(len(data)) < r.Length {
		return nil, io.ErrUnexpectedEOF
	}
	return data[:r.Length], nil
}

// download fetches a whole body, within fetchTimeout.
func (t *track) download(ctx context.Context, req egress.Request) ([]byte, *body, error) {
	timeout := fetchTimeout
	if t.list != nil {
		timeout = max(timeout, 3*t.target())
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		select {
		case <-t.clk.After(timeout):
			cancel(ErrStalled)
		case <-ctx.Done():
		}
	}()
	b, err := open(ctx, t.fetch, t.clk, req)
	if err != nil {
		return nil, nil, err
	}
	defer b.Close()
	data, err := b.during(ctx, func() ([]byte, error) { return io.ReadAll(b) })
	return data, b, err
}

// playlist downloads the track's media playlist.
func (t *track) playlist(ctx context.Context) (*hls.Playlist, *url.URL, error) {
	t.loaded = t.clk.Now()
	data, b, err := t.download(ctx, egress.Request{URL: t.url, Header: t.header, Limit: egress.MaxHLSPlaylist})
	if err != nil {
		return nil, nil, err
	}
	p, err := parsePlaylist(data, b.url)
	if err != nil {
		return nil, nil, err
	}
	if p.Media == nil {
		return nil, nil, errors.New("expected an HLS media playlist, got a master playlist")
	}
	return p, b.url, nil
}

// reload waits until the playlist may have news and queues it. A failure
// is only noted: next gives up once it has waited long enough.
func (t *track) reload(ctx context.Context) error {
	pause := t.target()
	if !t.changed {
		pause /= 2 // RFC 8216, 6.3.4
	}
	if err := wait(ctx, t.clk, t.loaded.Add(pause).Sub(t.clk.Now())); err != nil {
		return err
	}
	t.changed = false
	p, _, err := t.playlist(ctx)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, ErrUnsupported) {
			return err
		}
		t.err = err
		return nil
	}
	segs := p.Media.Segments
	if len(segs) == 0 {
		t.ended = p.Media.Ended
		return nil
	}
	if t.from != nil {
		t.begin(p, *t.from)
		return nil
	}
	first, last := segs[0].Sequence, segs[len(segs)-1].Sequence
	if last <= t.seq { // nothing new, or an old copy
		t.ended = p.Media.Ended && last == t.seq
		return nil
	}
	t.err = nil
	if missed := first - t.seq - 1; missed > 0 {
		// They left the playlist before we saw them.
		t.gap += time.Duration(min(missed, hls.MaxSegments)) * t.target()
	}
	t.take(p, int(max(0, t.seq+1-first)))
	return nil
}

// take queues a playlist's segments from index i on.
func (t *track) take(p *hls.Playlist, i int) {
	segs := p.Media.Segments
	t.list, t.queue, t.changed, t.ended = p, segs[i:], true, p.Media.Ended
	if len(segs) > 0 {
		t.seq = segs[len(segs)-1].Sequence
	}
}

// begin picks where to start in the first playlist of a connection: after
// last, if this is the same stream, else close to the live edge.
func (t *track) begin(p *hls.Playlist, last position) {
	segs := p.Media.Segments
	t.from = nil
	if len(segs) == 0 {
		t.take(p, 0)
		t.from = &last
		return
	}
	first, newest := segs[0], segs[len(segs)-1]
	dated := !last.end.IsZero() && !first.Time.IsZero()
	switch {
	case last.valid && last.follows(segs):
		t.take(p, int(min(max(0, last.seq+1-first.Sequence), int64(len(segs)))))
		t.seq = max(t.seq, last.seq)
		if missed := first.Sequence - last.seq - 1; missed > 0 {
			t.gap = time.Duration(min(missed, hls.MaxSegments)) * t.target()
			if dated {
				t.gap = max(0, first.Time.Sub(last.end))
			}
		}
	case last.valid && dated && newest.End().After(last.end.Add(-staleBy*newest.Duration)):
		// Numbered anew, but the date-times tell where we were.
		i := 0
		for i < len(segs) && segs[i].Time.Before(last.end.Add(-segs[i].Duration/2)) {
			i++
		}
		t.take(p, i)
		if i < len(segs) {
			t.gap = max(0, segs[i].Time.Sub(last.end))
		}
		t.restarted = true
	default:
		i := max(0, len(segs)-liveStart)
		if p.Media.Ended {
			i = 0 // not live: all of it
		}
		t.take(p, i)
		t.restarted = last.valid
	}
}

// follows reports whether segs go on with the numbering of p.
func (p position) follows(segs []hls.Segment) bool {
	first, newest := segs[0], segs[len(segs)-1]
	if p.seq < 0 || p.seq > newest.Sequence+staleBy {
		return false
	}
	const slack = 2 * time.Second
	if i := p.seq - first.Sequence; i >= 0 && i < int64(len(segs)) {
		at := segs[i].Time
		return p.start.IsZero() || at.IsZero() || at.Sub(p.start).Abs() < slack
	}
	if p.seq < first.Sequence {
		return p.end.IsZero() || first.Time.IsZero() || first.Time.After(p.end.Add(-slack))
	}
	return true
}

// wait sleeps for d on clk, or until ctx ends.
func wait(ctx context.Context, clk clock.Clock, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	select {
	case <-clk.After(d):
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// boundary reports whether p can't go on in the run of last.
func (p piece) boundary(last position) bool {
	return p.restarted || p.jumped || p.gap > 0 || !bytes.Equal(p.init, last.init)
}

func (p piece) position() position {
	return position{valid: true, seq: p.Sequence, start: p.Time, end: p.End(), init: p.init}
}
