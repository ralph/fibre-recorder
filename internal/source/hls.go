package source

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"fibre-recorder/internal/egress"
	"fibre-recorder/internal/hls"
)

// connectHLS settles on a variant and its audio, and finds the place to
// start. body is the playlist at base, the stream's URL after redirects.
func (l *Live) connectHLS(ctx context.Context, header http.Header, body []byte, base *url.URL) error {
	p, err := parsePlaylist(body, base)
	if err != nil {
		return err
	}
	// follow loads the media playlist at a URI of the master and stays with
	// the URL that answers.
	follow := func(which Track, uri string) (*track, *hls.Playlist, error) {
		t := &track{fetch: l.o.Fetch, clk: l.o.Clock, header: header, dead: &l.dead[which], url: p.URL(uri)}
		if t.url == "" {
			return nil, nil, errors.New("the HLS master playlist has no http or https URL for the stream")
		}
		media, from, err := t.playlist(ctx)
		if err != nil {
			return nil, nil, err
		}
		t.url = from.String()
		return t, media, nil
	}
	var variant hls.Variant
	last := l.last
	info := Info{HLS: true}
	r := &hlsReader{l: l}
	if p.Master == nil {
		if l.variant.URI != "" {
			last.seq = -1 // numbered on its own
		}
		r.main = &track{fetch: l.o.Fetch, clk: l.o.Clock, header: header, dead: &l.dead[Main], url: base.String(), loaded: l.o.Clock.Now()}
		r.main.begin(p, last)
	} else {
		var ok bool
		if variant, ok = sameVariant(p.Master.Variants, l.variant); !ok {
			variant = pickVariant(p.Master.Variants, l.o.MaxHeight)
			last.seq = -1 // numbered on its own
		}
		audio, skipped := pickAudio(p.Master.Audio, variant)
		info.Height, info.Bandwidth = variant.Height, variant.Bandwidth
		info.SeparateAudio, info.SkippedAudio = audio.URI != "", skipped
		var media *hls.Playlist
		if r.main, media, err = follow(Main, variant.URI); err != nil {
			return err
		}
		r.main.begin(media, last)
		if info.SeparateAudio {
			if r.audio, media, err = follow(Audio, audio.URI); err != nil {
				return err
			}
			r.audio.begin(media, position{})
		}
	}
	if last.valid && info.SeparateAudio != l.info.SeparateAudio {
		r.main.restarted = true // other tracks than in the last run
	}
	r.info, r.variant = info, variant
	l.conn = r
	return nil
}

// pickVariant picks the highest bandwidth among the variants no taller than
// maxHeight (0: no limit), then among those that don't give a height; if
// all are taller, the lowest picture. Audio-only variants count only when
// there is nothing else.
func pickVariant(vs []hls.Variant, maxHeight int) hls.Variant {
	if maxHeight == 1080 {
		maxHeight = 1088 // how H.264 codes 1080 lines, and some say so
	}
	rank := func(v hls.Variant) int { // the lowest wins
		switch {
		case audioOnly(v):
			return math.MaxInt
		case maxHeight > 0 && v.Height > maxHeight:
			return v.Height
		case maxHeight > 0 && v.Height == 0:
			return 1
		}
		return 0
	}
	return slices.MinFunc(vs, func(a, b hls.Variant) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(b.Bandwidth, a.Bandwidth))
	})
}

// audioOnly reports whether a variant says it has no picture.
func audioOnly(v hls.Variant) bool {
	if v.Height > 0 || v.Codecs == "" {
		return false
	}
	for c := range strings.SplitSeq(v.Codecs, ",") {
		kind, _, _ := strings.Cut(strings.TrimSpace(c), ".")
		switch kind {
		case "mp4a", "ac-3", "ec-3", "ac-4", "Opus", "opus", "fLaC", "flac":
		default:
			return false
		}
	}
	return true
}

// sameVariant finds a variant again after a reconnect, whatever its URI.
func sameVariant(vs []hls.Variant, pin hls.Variant) (hls.Variant, bool) {
	for _, v := range vs {
		uri := v.URI
		v.URI = pin.URI
		if v == pin && pin.URI != "" {
			v.URI = uri
			return v, true
		}
	}
	return hls.Variant{}, false
}

// pickAudio picks the variant's audio rendition, the default one if there
// is one, and counts the separate ones left out. Without a URI the audio is
// inside the variant.
func pickAudio(rs []hls.Rendition, v hls.Variant) (best hls.Rendition, skipped int) {
	score := func(r hls.Rendition) int {
		switch {
		case r.Default:
			return 2
		case r.Autoselect:
			return 1
		}
		return 0
	}
	found := false
	for _, r := range rs {
		if v.AudioGroup == "" || r.Group != v.AudioGroup {
			continue
		}
		if r.URI == v.URI {
			r.URI = "" // an audio-only variant is its own rendition
		}
		if r.URI != "" {
			skipped++
		}
		if !found || score(r) > score(best) {
			best, found = r, true
		}
	}
	if best.URI != "" {
		skipped--
	}
	return best, skipped
}

// hlsReader reads an HLS stream: one media playlist, or two with the audio
// lined up next to the video.
type hlsReader struct {
	l       *Live
	info    Info        // these two are l's from the first chunk on
	variant hls.Variant // zero for a lone media playlist
	main    *track
	audio   *track  // nil: the audio is inside main
	ready   []Chunk // to hand over, in order

	// With separate audio:
	lined bool   // the audio has been lined up on this connection
	held  *piece // the next audio segment, downloaded but not handed over
	sent  *piece // the last one handed over in this run, nil at its start
	since piece  // the first video segment of this run, without its data
}

func (h *hlsReader) close() {}

func (h *hlsReader) next(ctx context.Context) (Chunk, error) {
	if len(h.ready) == 0 {
		v, err := h.main.next(ctx)
		if err != nil {
			return Chunk{}, err
		}
		boundary := v.boundary(h.l.last)
		if h.audio == nil {
			h.ready = []Chunk{v.chunk(Main, boundary)}
		} else if h.ready, err = h.line(ctx, v, boundary); err != nil {
			return Chunk{}, err
		}
		h.l.last, h.l.info, h.l.variant = v.at, h.info, h.variant
	}
	c := h.ready[0]
	h.ready[0] = Chunk{} // don't keep its data while waiting for the next
	h.ready = h.ready[1:]
	return c, nil
}

// Separate audio is lined up by time, never by sequence number: renditions
// number on their own. A segment's time is its date-time if both tracks have
// one, else its media timestamp.

// slack is how far segments that belong together may be apart: audio frames
// don't end where pictures do.
const slack = 100 * time.Millisecond

// maxTail is how many audio segments may follow the last video before a
// discontinuity.
const maxTail = 10

// The most audio that may belong to one video segment. Without a limit,
// timestamps that don't advance would fill the memory.
const (
	maxAudioSegments = 1000
	maxAudio         = egress.MaxSegment
)

// line returns v and the audio that starts before v ends. At a run boundary
// the old run's audio comes first, and the new run's audio starts with the
// segment that covers the start of v, even if the old run had it already.
func (h *hlsReader) line(ctx context.Context, v piece, boundary bool) ([]Chunk, error) {
	var out []Chunk
	count, size := 0, 0
	tooMuch := func(a piece) bool {
		count++
		size += len(a.data)
		return count > maxAudioSegments || size > maxAudio
	}
	switch {
	case !h.lined:
		if err := h.seek(ctx, v); err != nil {
			return nil, err
		}
		h.lined, boundary = true, true
	case v.jumped:
		// The audio has the same discontinuity (RFC 8216, 6.2.4). What
		// comes before it is the old run's.
		for n := 0; ; n++ {
			a, err := h.peek(ctx)
			if err == io.EOF {
				return nil, errRealign // only the audio ended
			}
			if err != nil {
				return nil, err
			}
			if a.jumped {
				break
			}
			if n == maxTail || tooMuch(a) {
				return nil, errRealign
			}
			out = append(out, a.chunk(Audio, false))
			h.held = nil
		}
	case boundary && h.sent != nil && h.held == nil:
		if d, err := h.reach(v); err != nil {
			return nil, err
		} else if d > slack {
			h.held = h.sent
		}
	}
	if boundary {
		h.sent, h.since = nil, v
		h.since.data = nil
	}
	out = append(out, v.chunk(Main, boundary))
	for {
		if h.sent != nil && h.held == nil {
			// Don't wait for audio that isn't due yet.
			if d, err := h.reach(v); err != nil {
				return nil, err
			} else if d >= v.Duration-slack {
				break
			}
		}
		a, err := h.peek(ctx)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if a.jumped && h.sent != nil {
			break // the video's discontinuity has to come first
		}
		d, err := offset(a, v)
		if err != nil {
			return nil, err
		}
		if d >= v.Duration-slack {
			break
		}
		if tooMuch(a) {
			return nil, errRealign
		}
		if h.sent == nil && d+a.Duration <= slack {
			h.held = nil // ends before the run starts
			continue
		}
		if h.sent != nil && !bytes.Equal(a.init, h.sent.init) {
			return nil, errRealign // needs a new run, which only the video can start
		}
		out = append(out, a.chunk(Audio, false))
		h.sent, h.held = &a, nil
	}
	// Audio that stays away means the two have lost each other.
	if d, err := h.reach(v); err != nil {
		return nil, err
	} else if -d > h.audio.patience() {
		return nil, errRealign
	}
	return out, nil
}

// peek returns the next audio segment without taking it.
func (h *hlsReader) peek(ctx context.Context) (piece, error) {
	if h.held == nil {
		a, err := h.audio.next(ctx)
		if err != nil {
			return piece{}, err
		}
		if a.restarted {
			return piece{}, errRealign // its timestamps may have started anew
		}
		h.held = &a
	}
	return *h.held, nil
}

// reach is how far past the start of v the audio of this run goes.
func (h *hlsReader) reach(v piece) (time.Duration, error) {
	if h.sent == nil {
		return offset(h.since, v)
	}
	d, err := offset(*h.sent, v)
	return d + h.sent.Duration, err
}

// offset is how long after b a starts.
func offset(a, b piece) (time.Duration, error) {
	if !a.Time.IsZero() && !b.Time.IsZero() {
		return a.Time.Sub(b.Time), nil
	}
	if a.stamped && b.stamped {
		return a.stamp.Sub(b.stamp), nil
	}
	return 0, fmt.Errorf("%w: the separate audio has no timestamps to line it up with", ErrUnsupported)
}

// seek finds the audio segment that covers the start of v.
func (h *hlsReader) seek(ctx context.Context, v piece) error {
	t, segs := h.audio, h.audio.list.Media.Segments
	if len(segs) == 0 {
		return nil // line waits for the first
	}
	i := max(0, len(segs)-liveStart)
	if !v.Time.IsZero() && !segs[0].Time.IsZero() {
		i = 0
		for i+1 < len(segs) && !segs[i+1].Time.IsZero() && !segs[i+1].Time.After(v.Time.Add(slack)) {
			i++
		}
		t.take(t.list, i)
		return nil
	}
	from, to := 0, len(segs) // where to look
	if t.list.Media.Periods && h.main.list.Media.Periods {
		// Timestamps compare only within a period.
		for from < to && segs[from].Period < v.Period {
			from++
		}
		for to > from && segs[to-1].Period > v.Period {
			to--
		}
		if from == to {
			t.take(t.list, from) // line sorts it out
			return nil
		}
		i = max(i, from)
		i = min(i, to-1)
	}
	missing := map[int]bool{}
	// Only a download shows a segment's timestamp. Guess from the live
	// edge, then step by the durations until the guess is right.
	for tries := 0; tries < 10; tries++ {
		for i < to && (segs[i].Gap || missing[i]) {
			missing[i] = true
			i++
		}
		if i == to {
			t.take(t.list, to)
			return nil
		}
		p, err := t.load(ctx, segs[i])
		if err != nil && !final(ctx, err) {
			missing[i] = true
			continue
		}
		if err != nil {
			return err
		}
		d, err := offset(v, p)
		if err != nil {
			return err
		}
		next := i
		for next > from && d < -slack {
			next--
			d += segs[next].Duration
		}
		for next+1 < to && d >= segs[next].Duration-slack {
			d -= segs[next].Duration
			next++
		}
		for next < i && (segs[next].Gap || missing[next]) {
			next++
		}
		if next == i {
			t.take(t.list, i+1)
			h.held = &p
			return nil
		}
		i = next
	}
	return errRealign
}
