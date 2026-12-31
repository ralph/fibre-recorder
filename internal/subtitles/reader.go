package subtitles

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/ralph/fibre-recorder/internal/clock"
	"github.com/ralph/fibre-recorder/internal/egress"
	"github.com/ralph/fibre-recorder/internal/hls"
)

// Info describes a subtitle track, as the stream's playlist has it.
type Info struct {
	Name            string `json:"name,omitempty"`
	Language        string `json:"language,omitempty"`
	Forced          bool   `json:"forced,omitempty"`
	Characteristics string `json:"characteristics,omitempty"`
}

// Track is a subtitle track of a stream.
type Track struct {
	Info
	URL string // of its playlist; may hold credentials: never log it
}

// Fetcher is *egress.Client.
type Fetcher interface {
	Fetch(ctx context.Context, req egress.Request) (*egress.Response, error)
}

const (
	maxSegment = 1_000_000 // bytes
	// fetchTime is how long one request may take.
	fetchTime = 15 * time.Second
	// early is how much more than asked for is read at the start: what
	// comes too early is easily left out.
	early = 15 * time.Second
	// tries is how often a segment is asked for, and how many failures in
	// a row Failed hears of.
	tries            = 3
	minWait, maxWait = time.Second, 30 * time.Second
)

// ErrUnsupported is a track that will never work.
var ErrUnsupported = errors.New("unsupported subtitles")

// Reader reads a live subtitle track.
type Reader struct {
	Fetch  Fetcher
	Clock  clock.Clock
	Header http.Header // the channel's
	// Behind is how far behind the live edge to start.
	Behind time.Duration
	// Cues gets each segment that has something in it, in order. The times
	// are on the stream's clock.
	Cues func(*File)
	// Failed hears why subtitles are missing. The error has no address in
	// it. Reading goes on, but for ErrUnsupported.
	Failed func(error)
}

// Read reads t until ctx ends, or the track does.
func (r *Reader) Read(ctx context.Context, t Track) {
	var (
		next     int64 = math.MaxInt64 // the media sequence number to go on with; at first, none
		failures int
		tried    int // the next segment
		head     []byte
		headOf   hls.Map // what head was loaded from
	)
	fail := func(err error) (stop bool) {
		if ctx.Err() != nil {
			return true
		}
		failures++
		stop = errors.Is(err, ErrUnsupported)
		if stop || failures == tries {
			r.Failed(err)
		}
		return stop
	}
	for {
		var wait time.Duration
		p, err := r.playlist(ctx, t.URL)
		if err != nil {
			if fail(err) {
				return
			}
			wait = min(minWait<<min(failures, 10), maxWait)
		} else {
			media := p.Media
			wait = min(max(media.Target, minWait), maxWait)
			end := media.Sequence + int64(len(media.Segments))
			if next > end { // the start, or the numbers started over
				next, tried = end-int64(recent(media, r.Behind+early)), 0
			}
			next = max(next, media.Sequence)
			if next == end {
				wait = max(wait/2, minWait)
			}
			for next < end {
				s := media.Segments[next-media.Sequence]
				var f *File
				if s.Map != headOf { // most have none
					if head, err = nil, nil; s.Map != (hls.Map{}) {
						head, err = r.header(ctx, p.URL(s.Map.URI), s.Map)
					}
					if err == nil {
						headOf = s.Map
					}
				}
				if err == nil {
					f, err = r.segment(ctx, p.URL(s.URI), s, head)
				}
				if err != nil {
					if fail(err) {
						return
					}
					if tried++; tried < tries {
						wait = minWait
						break // the playlist may have changed
					}
				} else {
					failures = 0
					if len(f.Cues) > 0 {
						r.Cues(f)
					}
				}
				next, tried = next+1, 0
			}
			if media.Ended && next == end {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-r.Clock.After(wait):
		}
	}
}

// recent is how many segments at the end of a playlist cover d.
func recent(m *hls.Media, d time.Duration) (n int) {
	if m.Ended {
		return len(m.Segments)
	}
	for n < len(m.Segments) && d > 0 {
		n++
		d -= m.Segments[len(m.Segments)-n].Duration
	}
	return n
}

func (r *Reader) playlist(ctx context.Context, address string) (*hls.Playlist, error) {
	body, base, err := r.get(ctx, address, egress.MaxHLSPlaylist, hls.Range{})
	if err != nil {
		return nil, err
	}
	p, err := hls.Parse(bytes.NewReader(body), base)
	switch {
	case errors.Is(err, hls.ErrUnsupported), errors.Is(err, hls.ErrTooBig):
		return nil, fmt.Errorf("%w: %w", ErrUnsupported, err)
	case err != nil:
		return nil, err
	case p.Media == nil:
		return nil, fmt.Errorf("%w: a master playlist where a media playlist belongs", ErrUnsupported)
	}
	return p, nil
}

// header loads what a playlist has all its segments start with (EXT-X-MAP).
func (r *Reader) header(ctx context.Context, address string, m hls.Map) ([]byte, error) {
	if address == "" {
		return nil, errors.New("a header has no http or https URL")
	}
	body, _, err := r.get(ctx, address, maxSegment, m.Range)
	if err != nil {
		return nil, err
	}
	if _, err := Parse(body); errors.Is(err, ErrNotWebVTT) {
		return nil, fmt.Errorf("%w: in MP4", ErrUnsupported)
	}
	return body, nil
}

func (r *Reader) segment(ctx context.Context, address string, s hls.Segment, head []byte) (*File, error) {
	switch {
	case s.Encrypted:
		return nil, fmt.Errorf("%w: encrypted", ErrUnsupported)
	case address == "":
		return nil, errors.New("a segment has no http or https URL")
	}
	body, _, err := r.get(ctx, address, maxSegment, s.Range)
	if err != nil {
		return nil, err
	}
	if len(head) > 0 && !bytes.HasPrefix(bytes.TrimPrefix(body, []byte("\ufeff")), []byte("WEBVTT")) {
		body = slices.Concat(head, []byte("\n\n"), body)
	}
	return Parse(body)
}

func (r *Reader) get(ctx context.Context, address string, limit int64, part hls.Range) ([]byte, *url.URL, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTime)
	defer cancel()
	header := r.Header.Clone()
	if part.Length > 0 {
		if header == nil {
			header = http.Header{}
		}
		header.Set("Range", "bytes="+strconv.FormatInt(part.Offset, 10)+"-"+strconv.FormatInt(part.Offset+part.Length-1, 10))
	}
	resp, err := r.Fetch.Fetch(ctx, egress.Request{URL: address, Header: header, Limit: limit})
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if part.Length > 0 && resp.Status != http.StatusPartialContent {
		return nil, nil, errors.New("the server doesn't send parts of a file")
	}
	body, err := io.ReadAll(resp.Body)
	return body, resp.URL, err
}
