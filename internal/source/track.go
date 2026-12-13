package source

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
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
	// newest is the last sequence number its playlist had, and seen when
	// that was loaded: how far the numbering can have moved on since.
	newest int64
	seen   time.Time
}

// piece is a downloaded segment.
type piece struct {
	hls.Segment
	init, data []byte
	stamp      mediatime.Stamp
	stamped    bool
	gap        time.Duration // missing before it
	jumped     bool          // a discontinuity before it
	restarted  bool          // doesn't follow on what came before
	lost       bool          // an unknown amount is missing before it
	behind     time.Duration // published after it
	at         position
}

// track follows one media playlist and downloads its segments in order.
type track struct {
	fetch  Fetcher
	clk    clock.Clock
	header http.Header
	dead   *int64 // in Live.dead
	url    string // after redirects: the original may open a new session each time; secret

	list    *hls.Playlist // the last one that had news
	queue   []hls.Segment // from list, not downloaded yet
	at      position      // the last one queued
	waiting bool          // for a segment to begin with; at is the last of the old connection
	loaded  time.Time     // when the playlist was last asked for
	changed bool          // whether that brought news
	ended   bool
	err     error // why the last playlist or segment failed

	initMap hls.Map // what init was loaded for
	init    []byte

	// Carried over to the next piece.
	gap                     time.Duration
	jumped, restarted, lost bool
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
	failed, skip := int64(-1), false
	for {
		if len(t.queue) > 0 {
			s := t.queue[0]
			t.queue = t.queue[1:]
			if !s.Gap {
				p, err := t.load(ctx, s)
				if err == nil {
					p.gap, p.jumped, p.restarted, p.lost = t.gap, t.jumped || s.Discontinuity, t.restarted, t.lost
					for _, later := range t.queue {
						p.behind += later.Duration
					}
					t.gap, t.jumped, t.restarted, t.lost, t.err = 0, false, false, false, nil
					return p, nil
				}
				if final(ctx, err) {
					return piece{}, err
				}
				t.err = err
				if failed < 0 {
					failed = s.Sequence
				}
				// What the server doesn't have won't come back, nor what
				// already ended the last connection: a reconnect would only
				// start at it again.
				skip = skip || s.Sequence == *t.dead || answered(err, http.StatusNotFound, http.StatusGone)
			}
			t.gap += s.Duration
			t.jumped = t.jumped || s.Discontinuity
		} else if t.ended {
			return piece{}, io.EOF
		}
		if !(skip && len(t.queue) > 0) && t.clk.Now().Sub(began) >= t.patience() {
			*t.dead = failed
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
	if s.Encrypted || s.Map.Encrypted {
		return piece{}, fmt.Errorf("%w: it is encrypted", ErrUnsupported)
	}
	for i := 1; ; i++ {
		p, err := t.loadOnce(ctx, s)
		if err == nil || i == attempts || final(ctx, err) {
			return p, err
		}
		if err := wait(ctx, t.clk, retryDelay); err != nil {
			return piece{}, err
		}
	}
}

// final reports whether trying again can't help.
func final(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, ErrUnsupported)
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
	p := piece{Segment: s, init: t.init, data: data, at: t.positionOf(s)}
	p.at.init = t.init
	p.stamp, p.stamped = mediatime.First(p.init, p.data)
	return p, nil
}

// checkSegment makes sure a segment is MPEG-TS, cut to whole packets, or
// complete fMP4 with an init section.
func checkSegment(b []byte, hasInit bool) ([]byte, error) {
	if at, ok := tsStart(b[:min(len(b), sniffLen)]); ok {
		b = b[at:]
		return b[:len(b)/packet*packet], nil
	}
	if len(b) >= 8 {
		switch string(b[4:8]) {
		case "styp", "ftyp", "moov", "moof", "sidx", "emsg", "prft", "free":
			if !hasInit {
				return nil, fmt.Errorf("%w: fMP4 segments without an init section", ErrUnsupported)
			}
			if !complete(b) {
				return nil, errors.New("a segment is cut short")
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

// complete reports whether b is whole fMP4 boxes, with the media data after
// each fragment's header.
func complete(b []byte) bool {
	pending := false
	for len(b) > 0 {
		if len(b) < 8 {
			return false
		}
		size := uint64(binary.BigEndian.Uint32(b))
		switch {
		case size == 0: // to the end
			size = uint64(len(b))
		case size == 1 && len(b) >= 16:
			size = binary.BigEndian.Uint64(b[8:])
		}
		if size < 8 || size > uint64(len(b)) {
			return false
		}
		switch string(b[4:8]) {
		case "moof":
			pending = true
		case "mdat":
			pending = false
		}
		b = b[size:]
	}
	return !pending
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
	req := egress.Request{URL: u, Header: t.header, Limit: limit}
	if r.Length == 0 {
		data, _, err := t.download(ctx, req, (*body).all)
		return data, err
	}
	req.Header = http.Header{}
	maps.Copy(req.Header, t.header)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", r.Offset, r.Offset+r.Length-1))
	data, _, err := t.download(ctx, req, func(b *body) ([]byte, error) { return b.part(r) })
	return data, err
}

// download sends a request and reads the answer, within fetchTimeout. It
// also returns the URL the answer came from.
func (t *track) download(ctx context.Context, req egress.Request, read func(*body) ([]byte, error)) ([]byte, *url.URL, error) {
	timeout := fetchTimeout
	if t.list != nil {
		timeout = max(timeout, 3*t.target())
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		if wait(ctx, t.clk, timeout) == nil {
			cancel(ErrStalled)
		}
	}()
	b, err := open(ctx, t.fetch, t.clk, req)
	if err != nil {
		return nil, nil, err
	}
	defer b.Close()
	data, err := b.during(ctx, func() ([]byte, error) { return read(b) })
	return data, b.url, err
}

// playlist downloads the track's media playlist.
func (t *track) playlist(ctx context.Context) (*hls.Playlist, *url.URL, error) {
	t.loaded = t.clk.Now()
	data, from, err := t.download(ctx, egress.Request{URL: t.url, Header: t.header, Limit: egress.MaxHLSPlaylist}, (*body).all)
	if err != nil {
		return nil, nil, err
	}
	p, err := parsePlaylist(data, from)
	if err != nil {
		return nil, nil, err
	}
	if p.Media == nil {
		return nil, nil, errors.New("expected an HLS media playlist, got a master playlist")
	}
	return p, from, nil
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
		if final(ctx, err) {
			return err
		}
		if refused(err) && refused(t.err) {
			return err // the session is over: reconnect before more is lost
		}
		t.err = err
		return nil
	}
	segs := p.Media.Segments
	if len(segs) == 0 {
		t.ended = p.Media.Ended
		return nil
	}
	if t.waiting {
		t.begin(p, t.at)
		return nil
	}
	if last := segs[len(segs)-1].Sequence; last <= t.at.seq { // nothing new, or an old copy
		t.ended = p.Media.Ended && last == t.at.seq
		return nil
	}
	t.err = nil
	if segs[0].Sequence > t.at.seq+1 || !t.at.follows(segs, t.clk.Now(), t.patience()) { // missed some, or numbered anew
		t.begin(p, t.at)
	} else {
		t.resume(p, t.at)
	}
	return nil
}

// answered reports whether err is an answer with one of these statuses.
func answered(err error, codes ...int) bool {
	var status *egress.StatusError
	return errors.As(err, &status) && slices.Contains(codes, status.Code)
}

// refused reports whether the server turned a request down for good, as it
// does once a session or a signed URL has expired.
func refused(err error) bool {
	return answered(err, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusGone)
}

// take queues a playlist's segments from index i on.
func (t *track) take(p *hls.Playlist, i int) {
	segs := p.Media.Segments
	t.list, t.queue, t.changed, t.ended, t.waiting = p, segs[i:], true, p.Media.Ended, false
	t.at = t.positionOf(segs[len(segs)-1])
}

// resume queues what comes after last in a playlist with the same
// numbering, and counts what left it before we saw it.
func (t *track) resume(p *hls.Playlist, last position) {
	segs := p.Media.Segments
	first := segs[0]
	t.take(p, int(min(max(0, last.seq+1-first.Sequence), int64(len(segs)))))
	if t.at.seq < last.seq { // an old copy: don't queue last again
		t.at = last
	}
	if missed := first.Sequence - last.seq - 1; missed > 0 {
		if last.end.IsZero() || first.Time.IsZero() {
			t.gap += time.Duration(missed) * meanDuration(segs) // follows checked that it's plausible
		} else {
			t.gap += max(0, first.Time.Sub(last.end))
		}
	}
}

// begin picks where to start in the first playlist of a connection: after
// last, if this is the same stream, else close to the live edge.
func (t *track) begin(p *hls.Playlist, last position) {
	wait := func() { t.list, t.changed, t.ended, t.waiting, t.at = p, true, p.Media.Ended, true, last }
	segs := p.Media.Segments
	if len(segs) == 0 {
		wait()
		return
	}
	newest := segs[len(segs)-1]
	switch {
	case last.valid && last.follows(segs, t.clk.Now(), 2*time.Second):
		t.resume(p, last)
	case last.valid && !last.end.IsZero() && !segs[0].Time.IsZero() && newest.End().After(last.end.Add(-staleBy*newest.Duration)):
		// Numbered anew, but the date-times tell where we were.
		i := 0
		for i < len(segs) && segs[i].Time.Before(last.end.Add(-segs[i].Duration/2)) {
			i++
		}
		if i == len(segs) { // an old copy: it has yet to get there
			wait()
			return
		}
		t.take(p, i)
		t.gap += max(0, segs[i].Time.Sub(last.end))
		t.restarted = true
	default:
		i := max(0, len(segs)-liveStart)
		if p.Media.Ended && !last.valid {
			i = 0 // not live: all of it
		}
		t.take(p, i)
		t.restarted, t.lost = last.valid, last.valid
	}
}

// follows reports whether segs go on with the numbering of p. The date-times
// of a segment may differ by tolerance: some packagers keep changing them.
func (p position) follows(segs []hls.Segment, now time.Time, tolerance time.Duration) bool {
	first, newest := segs[0], segs[len(segs)-1]
	if p.seq < 0 || p.seq > newest.Sequence+staleBy {
		return false
	}
	if i := p.seq - first.Sequence; i >= 0 && i < int64(len(segs)) {
		at := segs[i].Time
		return p.start.IsZero() || at.IsZero() || at.Sub(p.start).Abs() < tolerance
	}
	if p.seq < first.Sequence {
		if p.end.IsZero() || first.Time.IsZero() {
			// More than can have been published since, with room for uneven
			// segments, means that the packager started anew.
			most := 2*now.Sub(p.seen) + stallAfter
			return first.Sequence-p.newest-1 <= int64(most/meanDuration(segs))
		}
		return first.Time.After(p.end.Add(-tolerance))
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
	return !last.valid || p.restarted || p.jumped || p.gap > 0 || !bytes.Equal(p.init, last.init)
}

func (p piece) chunk(t Track, boundary bool) Chunk {
	return Chunk{Track: t, Data: p.data, Init: p.init, Boundary: boundary, Gap: p.gap, GapUnknown: p.lost, Time: p.Time, Duration: p.Duration, Behind: p.behind}
}

// positionOf is the position of a segment of t.list.
func (t *track) positionOf(s hls.Segment) position {
	segs := t.list.Media.Segments
	return position{valid: true, seq: s.Sequence, start: s.Time, end: s.End(), newest: segs[len(segs)-1].Sequence, seen: t.loaded}
}

// meanDuration is the average length of segs, and not 0.
func meanDuration(segs []hls.Segment) time.Duration {
	var sum time.Duration
	for _, s := range segs {
		sum += s.Duration
	}
	return max(sum/time.Duration(len(segs)), 100*time.Millisecond)
}
