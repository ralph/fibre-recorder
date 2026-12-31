package subtitles_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ralph/fibre-recorder/internal/clock"
	"github.com/ralph/fibre-recorder/internal/subtitles"
	"github.com/ralph/fibre-recorder/internal/testutil/streams"
)

func vtt(n int) streams.Segment {
	return streams.Segment{Duration: 2 * time.Second, Data: fmt.Appendf(nil, "WEBVTT\n\n00:%02d.000 --> 00:%02d.000\n%d\n", 2*n, 2*n+1, n)}
}

func playlist(n int) *streams.Playlist {
	p := &streams.Playlist{First: 100, PerLoad: 1}
	for i := range n {
		p.Segments = append(p.Segments, vtt(i))
	}
	return p
}

// read reads /subs.m3u8 for a while of fake time.
func read(t *testing.T, s *streams.Server, d time.Duration) (texts []string, failed []error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	defer cancel()
	r := subtitles.Reader{
		Fetch: s.Client(), Clock: clock.Real{}, Header: http.Header{"User-Agent": {"one"}}, Behind: time.Second,
		Cues: func(f *subtitles.File) {
			for _, c := range f.Cues {
				texts = append(texts, c.Text)
			}
		},
		Failed: func(err error) {
			if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "/subs") {
				t.Errorf("the error has the address: %v", err)
			}
			failed = append(failed, err)
		},
	}
	r.Read(ctx, subtitles.Track{URL: s.URL("/subs.m3u8")})
	return texts, failed
}

func numbers(from, to int) (out []string) {
	for ; from <= to; from++ {
		out = append(out, fmt.Sprint(from))
	}
	return out
}

func TestReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, p := streams.NewServer(t), playlist(20)
		p.Publish(12)
		s.AddHLS("subs", p)
		s.Fail("/subs/8.seg", 503, 200)               // comes the second time
		s.Fail("/subs/14.seg", 404, 404, 404)         // never
		s.Fail("/subs.m3u8", 200, 200, 200, 503, 503) // for a moment
		texts, failed := read(t, s, 10*time.Minute)
		// 1 s behind plus 15 s: 8 of 12. It ends with the playlist.
		if want := slices.Concat(numbers(4, 13), numbers(15, 19)); !slices.Equal(texts, want) {
			t.Errorf("got %v, want %v", texts, want)
		}
		if len(failed) > 1 {
			t.Errorf("failed with %v", failed)
		}
		for _, r := range s.Requests() {
			if r.UserAgent != "one" {
				t.Errorf("user agent %q", r.UserAgent)
			}
		}
	})
}

// A packager that starts over counts from another number.
func TestReaderRenumbered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, p := streams.NewServer(t), playlist(4)
		p.PerLoad, p.Endless = 0, true
		p.Publish(4)
		s.AddHLS("subs", p)
		time.AfterFunc(20*time.Second, func() { p.Renumber(3) })
		texts, _ := read(t, s, time.Minute)
		if want := slices.Concat(numbers(0, 3), numbers(0, 3)); !slices.Equal(texts, want) {
			t.Errorf("got %v", texts)
		}
	})
}

func TestReaderGivesUp(t *testing.T) {
	for name, change := range map[string]func(*streams.Segment){
		"encrypted": func(s *streams.Segment) { s.Encrypted = true },
		"MP4":       func(s *streams.Segment) { s.Init = []byte("x") },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, p := streams.NewServer(t), playlist(3)
				for i := range p.Segments {
					change(&p.Segments[i])
				}
				p.Publish(3)
				s.AddHLS("subs", p)
				texts, failed := read(t, s, time.Hour)
				if len(texts) > 0 || len(failed) != 1 || !errors.Is(failed[0], subtitles.ErrUnsupported) || s.Count("/subs.m3u8") != 1 {
					t.Errorf("got %v, failed with %v", texts, failed)
				}
			})
		})
	}
}

// A playlist that is gone is asked for again, but not often, and Failed
// hears of it once.
func TestReaderMissing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		_, failed := read(t, s, time.Hour)
		if n := s.Count("/subs.m3u8"); len(failed) != 1 || n < 100 || n > 130 {
			t.Errorf("%d requests, failed with %v", n, failed)
		}
	})
}

// A server that hangs is given up on after a while, each time.
func TestReaderHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, p := streams.NewServer(t), playlist(4)
		p.Publish(4)
		var once sync.Once
		s.AddHLS("subs", p)
		s.Handle("GET /subs/2.seg", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			once.Do(func() { <-r.Context().Done() })
			w.Write(p.Segments[2].Data)
		}))
		if texts, _ := read(t, s, time.Minute); !slices.Equal(texts, numbers(0, 3)) {
			t.Errorf("got %v", texts)
		}
	})
}

// The header may be a file of its own (RFC 8216, 3.5).
func TestReaderHeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, p := streams.NewServer(t), playlist(3)
		for i := range p.Segments {
			p.Segments[i].Init = []byte("WEBVTT\nX-TIMESTAMP-MAP=LOCAL:00:00.000,MPEGTS:900000")
			p.Segments[i].Data = p.Segments[i].Data[len("WEBVTT\n\n"):]
		}
		p.Publish(3)
		s.AddHLS("subs", p)
		if texts, failed := read(t, s, time.Minute); !slices.Equal(texts, numbers(0, 2)) || failed != nil {
			t.Errorf("got %v, failed with %v", texts, failed)
		}
	})
}
