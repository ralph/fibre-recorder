package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/egress"
	"fibre-recorder/internal/hls"
	"fibre-recorder/internal/mpegts"
	"fibre-recorder/internal/testutil/streams"
)

func options(s *streams.Server, path string) Options {
	return Options{
		Fetch: s.Client(),
		Clock: clock.Real{}, // fake in a synctest bubble
		Resolve: func(context.Context, bool) (Target, error) {
			return Target{URL: s.URL(path), Header: http.Header{"User-Agent": {"channel-ua"}}}, nil
		},
		MaxHeight: 1080,
	}
}

func start(t *testing.T, o Options) *Live {
	l := New(o)
	t.Cleanup(func() { l.Close() })
	return l
}

// script reads chunks until an error and writes them down: the tag of a
// Packets segment, upper case for Main and lower case for Audio, "|" before
// a boundary, "(6s)" before one with a known gap and "(?)" with an unknown
// one.
func script(t *testing.T, l *Live) (string, error) {
	t.Helper()
	var b strings.Builder
	for {
		c, err := l.Next(t.Context())
		if err != nil {
			return b.String(), err
		}
		if c.Boundary {
			b.WriteByte('|')
		}
		if c.Gap > 0 {
			fmt.Fprintf(&b, "(%v)", c.Gap)
		}
		if c.GapUnknown {
			b.WriteString("(?)")
		}
		b.WriteByte(streams.Tag(c.Data))
	}
}

func wantScript(t *testing.T, l *Live, want string, wantErr error) {
	t.Helper()
	got, err := script(t, l)
	if got != want || !errors.Is(err, wantErr) {
		t.Errorf("got %q, %v; want %q, %v", got, err, want, wantErr)
	}
	if err != nil && strings.Contains(err.Error(), "hunter2") {
		t.Errorf("the error leaks the URL: %v", err)
	}
}

// segments makes one segment per tag, each length long, from media time at.
// A "|" puts a discontinuity before the next one and restarts its
// timestamps at 1000 s.
func segments(tags string, at, length time.Duration, audio bool) []streams.Segment {
	return makeSegments(tags, at, length, func(at time.Duration, tag byte) []byte { return streams.Packets(at, audio, tag) })
}

// packedSegments is segments of packed audio.
func packedSegments(tags string, at, length time.Duration) []streams.Segment {
	return makeSegments(tags, at, length, streams.PackedAAC)
}

func makeSegments(tags string, at, length time.Duration, data func(time.Duration, byte) []byte) []streams.Segment {
	var out []streams.Segment
	jump := false
	for _, tag := range []byte(tags) {
		if tag == '|' {
			jump, at = true, 1000*time.Second
			continue
		}
		out = append(out, streams.Segment{Data: data(at, tag), Duration: length, Discontinuity: jump})
		at += length
		jump = false
	}
	return out
}

func date(segs []streams.Segment, from time.Time) []streams.Segment {
	for i := range segs {
		segs[i].Time = from
		from = from.Add(segs[i].Duration)
	}
	return segs
}

// MPEG-TS

func TestTSJoinsMidPacket(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		data := bytes.Repeat(streams.Packets(0, false, 'A'), 200)
		s.Handle("/ch1", &streams.Relay{Data: data, Join: 1000, Chunk: 10_000})
		l := start(t, options(s, "/ch1"))
		media, chunks := record(t, l)
		for i, c := range chunks[Main] {
			if c.Boundary != (i == 0) || c.GapUnknown || len(c.Data)%packet != 0 || len(c.Data) > maxChunk {
				t.Fatalf("chunk %d: boundary %v, %d bytes", i, c.Boundary, len(c.Data))
			}
		}
		got := media[Main]
		if want := data[packet*6:]; !bytes.Equal(got, want) {
			t.Errorf("got %d bytes, want %d", len(got), len(want))
		}
		if r := s.Requests(); len(r) != 1 || r[0].UserAgent != "channel-ua" {
			t.Errorf("requests: %+v", r)
		}
	})
}

func TestTSResync(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		a, b := bytes.Repeat(streams.Packets(0, false, 'A'), 4), bytes.Repeat(streams.Packets(0, false, 'B'), 4)
		// Bytes get lost in the middle of a packet.
		s.Handle("/ch1", &streams.Relay{Data: slices.Concat(a[:len(a)-100], b)})
		l := start(t, options(s, "/ch1"))
		media, _ := record(t, l)
		got := media[Main]
		for i := 0; i < len(got); i += packet {
			if got[i] != mpegts.SyncByte {
				t.Fatalf("no sync byte at %d", i)
			}
		}
		if !bytes.HasSuffix(got, b[packet:]) || len(got)%packet != 0 {
			t.Errorf("%d bytes, want the end of B in them", len(got))
		}
	})
}

func TestTSStallAndReconnect(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		data := bytes.Repeat(streams.Packets(0, false, 'A'), 10)
		r := &streams.Relay{Data: data, StallAfter: 4 * len(data) / 10}
		s.Handle("/ch1", r)
		o := options(s, "/ch1")
		l := start(t, o)
		n := 0
		read := func() error {
			for {
				c, err := l.Next(t.Context())
				if err != nil {
					return err
				}
				if n += len(c.Data); n == r.StallAfter+len(c.Data) && !(c.Boundary && c.GapUnknown) {
					t.Error("no boundary with an unknown gap after the reconnect")
				}
			}
		}
		began := o.Clock.Now()
		if err := read(); !errors.Is(err, ErrStalled) || n != r.StallAfter {
			t.Fatalf("%v after %d bytes", err, n)
		}
		if d := o.Clock.Now().Sub(began); d != stallAfter {
			t.Errorf("gave up after %v", d)
		}
		if err := read(); err != io.EOF || n != len(data) || r.Connections() != 2 {
			t.Errorf("%v after %d bytes, %d connections", err, n, r.Connections())
		}
	})
}

func TestTSDrop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		s.Handle("/ch1", &streams.Relay{Data: bytes.Repeat(streams.Packets(0, false, 'A'), 10), DropAfter: 5000})
		l := start(t, options(s, "/ch1"))
		_, err := script(t, l)
		var ee *egress.Error
		if !errors.As(err, &ee) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%v", err)
		}
	})
}

// A relay that goes over to something else, fast or slowly, must end.
func TestTSTurnsToJunk(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		data := append(streams.Packets(0, false, 'A'), bytes.Repeat([]byte("<html>"), 500_000)...)
		s.Handle("/fast", &streams.Relay{Data: data, Chunk: 100_000, Interval: 100 * time.Millisecond})
		s.Handle("/slow", &streams.Relay{Data: data, Chunk: 2000, Interval: time.Second})
		for _, path := range []string{"/fast", "/slow"} {
			began := time.Now()
			wantScript(t, start(t, options(s, path)), "|A", ErrNotMedia)
			if d := time.Since(began); d > stallAfter+5*time.Second || path == "/fast" && d > 3*time.Second {
				t.Errorf("%s: after %v", path, d)
			}
		}
	})
}

func TestSlowCallerIsNoStall(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		data := bytes.Repeat(streams.Packets(0, false, 'A'), 10)
		s.Handle("/ch1", &streams.Relay{Data: data, Chunk: len(data) / 2, Interval: time.Second})
		l := start(t, options(s, "/ch1"))
		if _, err := l.Next(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * stallAfter)
		if _, err := l.Next(t.Context()); err != nil {
			t.Error(err)
		}
	})
}

func TestCancel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		data := streams.Packets(0, false, 'A')
		s.Handle("/ch1", &streams.Relay{Data: append(data, data...), StallAfter: len(data)})
		s.AddHLS("ch2", &streams.Playlist{Segments: segments("AB", 0, 6*time.Second, false), Endless: true, PerLoad: 2})
		for _, path := range []string{"/ch1", "/ch2.m3u8"} {
			l := start(t, options(s, path))
			ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
			defer cancel()
			var err error
			for err == nil {
				_, err = l.Next(ctx)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s: %v", path, err)
			}
		}
	})
}

func TestNotMedia(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		page := func(body string) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body) })
		}
		s.Handle("/page", page("<html>Subscription expired hunter2</html>"))
		s.Handle("/dash", page(`<?xml version="1.0"?><MPD></MPD>`))
		s.Handle("/empty", page(""))
		s.Handle("/vars.m3u8", page("#EXTM3U\n#EXT-X-DEFINE:NAME=\"a\",VALUE=\"hunter2\"\n"))
		s.Handle("/huge.m3u8", page("#EXTM3U\n"+strings.Repeat("#\n", egress.MaxHLSPlaylist)))
		for path, want := range map[string]error{
			"/page": ErrNotMedia, "/dash": ErrUnsupported, "/empty": io.ErrUnexpectedEOF, "/vars.m3u8": ErrUnsupported, "/huge.m3u8": egress.ErrTooLarge,
		} {
			_, err := start(t, options(s, path)).Next(t.Context())
			if !errors.Is(err, want) || strings.Contains(err.Error(), "hunter2") {
				t.Errorf("%s: %v, want %v", path, err, want)
			}
		}
	})
}

// HLS, one playlist

func TestHLSFollows(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		p := &streams.Playlist{Segments: segments("ABCDEFGHIJ", 0, 2*time.Second, false), First: 500, Window: 4, PerLoad: 1}
		p.Publish(5) // B to E are listed
		s.AddHLS("ch1", p)
		wantScript(t, start(t, options(s, "/ch1.m3u8")), "|CDEFGHIJ", io.EOF)
		for i := range 10 {
			want := 1
			if i < 2 {
				want = 0
			}
			if n := s.Count(fmt.Sprintf("/ch1/%d.seg", i)); n != want {
				t.Errorf("segment %d fetched %d times, want %d", i, n, want)
			}
		}
		if r := s.Requests(); r[len(r)-1].UserAgent != "channel-ua" {
			t.Errorf("%+v", r[len(r)-1])
		}
	})
}

func TestHLSBehindTheLiveEdge(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		p := &streams.Playlist{Segments: segments("ABCDEFG", 0, 2*time.Second, false)}
		p.Publish(5)
		s.AddHLS("ch1", p)
		l := start(t, options(s, "/ch1.m3u8"))
		for i, want := range []time.Duration{4, 2, 0} {
			if c, err := l.Next(t.Context()); err != nil || c.Behind != want*time.Second {
				t.Errorf("segment %d: %v behind, %v", i, c.Behind, err)
			}
		}
	})
}

func TestHLSFinishedStreamIsReadFromTheStart(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		p := &streams.Playlist{Segments: segments("ABCDEFGH", 0, 2*time.Second, false)}
		p.Publish(8)
		s.AddHLS("ch1", p)
		l := start(t, options(s, "/ch1.m3u8"))
		wantScript(t, l, "|ABCDEFGH", io.EOF)
		wantScript(t, l, "", io.EOF) // and not again
	})
}

func TestHLSStartsBeforeTheFirstSegment(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		s.AddHLS("ch1", &streams.Playlist{Segments: segments("ABC", 0, 2*time.Second, false), First: 70, PerLoad: 1})
		wantScript(t, start(t, options(s, "/ch1.m3u8")), "|ABC", io.EOF)
	})
}

func TestHLSBoundaries(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		segs := segments("AB|CDEFGH", 0, 2*time.Second, false)
		segs[4].Gap = true // E is announced as missing
		p := &streams.Playlist{Segments: segs}
		p.Publish(8)
		s.AddHLS("ch1", p)
		s.Fail("/ch1/6.seg", 404, 503, 200)                     // G comes at the third try
		s.Fail("/ch1/7.seg", slices.Repeat([]int{404}, 100)...) // H never
		wantScript(t, start(t, options(s, "/ch1.m3u8")), "|AB|CD|(2s)FG", io.EOF)
	})
}

func TestHLSMissedSegments(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, dated := range []bool{false, true} {
			s := streams.NewServer(t)
			segs := segments("ABCDEFGHIJ", 0, 2*time.Second, false)
			gap := "4s" // two target durations
			if dated {
				date(segs, streams.Start)
				segs[4].Duration = time.Second
				date(segs, streams.Start)
				gap = "3s"
			}
			p := &streams.Playlist{Segments: segs, Window: 3, PerLoad: 5}
			p.Publish(3)
			s.AddHLS("ch1", p)
			// After ABC the playlist has moved on to FGH, then to HIJ.
			wantScript(t, start(t, options(s, "/ch1.m3u8")), "|ABC|("+gap+")FGHIJ", io.EOF)
		}
	})
}

func TestHLSStallResumesWithoutBoundary(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		p := &streams.Playlist{Segments: segments("ABCDEF", 0, 2*time.Second, false), First: 9}
		p.Publish(4)
		s.AddHLS("ch1", p)
		l := start(t, options(s, "/ch1.m3u8"))
		wantScript(t, l, "|BCD", ErrStalled)
		p.Publish(2)
		wantScript(t, l, "EF", io.EOF)
	})
}

func TestHLSReloadErrors(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		p := &streams.Playlist{Segments: segments("ABCDE", 0, 2*time.Second, false), PerLoad: 1}
		p.Publish(3)
		s.AddHLS("ch1", p)
		s.Fail("/ch1.m3u8", 200, 500, 404, 200)
		l := start(t, options(s, "/ch1.m3u8"))
		wantScript(t, l, "|ABCDE", io.EOF)

		// For good: the reason is reported.
		q := &streams.Playlist{Segments: segments("ABCDE", 0, 2*time.Second, false), PerLoad: 1}
		q.Publish(3)
		s.AddHLS("ch2", q)
		s.Fail("/ch2.m3u8", append([]int{200}, slices.Repeat([]int{403}, 100)...)...)
		got, err := script(t, start(t, options(s, "/ch2.m3u8")))
		var se *egress.StatusError
		if got != "|ABC" || !errors.As(err, &se) || se.Code != 403 {
			t.Errorf("%q, %v", got, err)
		}
	})
}

// An expired session must not cost more than it has to.
func TestHLSExpiredSession(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		p := &streams.Playlist{Segments: segments("ABCDE", 0, 2*time.Second, false)}
		p.Publish(3)
		s.AddHLS("ch1", p)
		s.Fail("/ch1.m3u8", 200, 403, 403)
		l := start(t, options(s, "/ch1.m3u8"))
		began := time.Now()
		if got, err := script(t, l); got != "|ABC" || !refused(err) || time.Since(began) > 5*time.Second {
			t.Errorf("%q, %v after %v", got, err, time.Since(began))
		}
		p.Publish(2)
		wantScript(t, l, "DE", io.EOF)
	})
}

// A segment that fails again after a reconnect must not be tried for ever.
func TestHLSFailingSegmentsAcrossReconnects(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		p := &streams.Playlist{Segments: segments("ABCDEFGHIJKLMNOP", 0, 2*time.Second, false)}
		p.Publish(16)
		s.AddHLS("ch1", p)
		for i := 1; i < 15; i++ {
			s.Fail(fmt.Sprintf("/ch1/%d.seg", i), slices.Repeat([]int{503}, 100)...)
		}
		l := start(t, options(s, "/ch1.m3u8"))
		var se *egress.StatusError
		if got, err := script(t, l); got != "|A" || !errors.As(err, &se) {
			t.Errorf("%q, %v", got, err)
		}
		wantScript(t, l, "|(28s)P", io.EOF)
	})
}

// The same numbers with other date-times are another stream, also while
// connected.
func TestHLSNumbersReused(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		p := &streams.Playlist{Segments: date(segments("ABCDEF", 0, 2*time.Second, false), streams.Start)}
		p.Publish(3)
		s.AddHLS("ch1", p)
		l := start(t, options(s, "/ch1.m3u8"))
		for range 3 {
			if _, err := l.Next(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		date(p.Segments, streams.Start.Add(10*time.Minute))
		p.Publish(3)
		wantScript(t, l, "|(9m54s)ABCDEF", io.EOF)
	})
}

// After a reconnect to a server that lags behind, nothing comes twice.
func TestHLSReconnectToLaggingServer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		segs := date(segments("ABCDEF", 0, 2*time.Second, false), streams.Start)
		p := &streams.Playlist{Segments: segs, Endless: true}
		p.Publish(3)
		s.AddHLS("ch1", p)
		q := &streams.Playlist{Segments: segs, First: 1000, PerLoad: 1}
		q.Publish(1)
		s.AddHLS("ch2", q)
		path := "/ch1.m3u8"
		o := options(s, "")
		o.Resolve = func(context.Context, bool) (Target, error) { return Target{URL: s.URL(path)}, nil }
		l := start(t, o)
		wantScript(t, l, "|ABC", ErrStalled)
		path = "/ch2.m3u8"
		wantScript(t, l, "|DEF", io.EOF)
	})
}

// Segments that are gone for good must not hold up the rest.
func TestHLSManyDeadSegments(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		p := &streams.Playlist{Segments: segments("ABCDEFGHIJKLMNOP", 0, 2*time.Second, false)}
		p.Publish(16)
		s.AddHLS("ch1", p)
		for i := 1; i < 15; i++ {
			s.Fail(fmt.Sprintf("/ch1/%d.seg", i), 404, 404, 404)
		}
		wantScript(t, start(t, options(s, "/ch1.m3u8")), "|A|(28s)P", io.EOF)
	})
}

func TestHLSReconnectAfterGap(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, dated := range []bool{false, true} {
			s := streams.NewServer(t)
			segs := segments("ABCDEFGHIJ", 0, 2*time.Second, false)
			if dated {
				date(segs, streams.Start)
			}
			p := &streams.Playlist{Segments: segs, Window: 3}
			p.Publish(3)
			s.AddHLS("ch1", p)
			l := start(t, options(s, "/ch1.m3u8"))
			wantScript(t, l, "|ABC", ErrStalled)
			p.Publish(7)
			wantScript(t, l, "|(8s)HIJ", io.EOF)
		}
	})
}

func TestHLSReconnectAfterRenumbering(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		p := &streams.Playlist{Segments: date(segments("ABCDEFGH", 0, 2*time.Second, false), streams.Start), First: 5000}
		p.Publish(4)
		s.AddHLS("ch1", p)
		l := start(t, options(s, "/ch1.m3u8"))
		wantScript(t, l, "|BCD", ErrStalled)
		p.Renumber(0)
		p.Publish(4)
		// The date-times tell that E is next.
		wantScript(t, l, "|EFGH", io.EOF)

		// Without them: the live edge, as at the start.
		q := &streams.Playlist{Segments: segments("ABCDEFGH", 0, 2*time.Second, false), First: 5000, Endless: true}
		q.Publish(3)
		s.AddHLS("ch2", q)
		l = start(t, options(s, "/ch2.m3u8"))
		wantScript(t, l, "|ABC", ErrStalled)
		q.Renumber(0)
		q.Publish(5)
		wantScript(t, l, "|(?)FGH", ErrStalled)

		// Higher numbers than can have been published since are new ones
		// too, after a reconnect and while connected.
		q.Renumber(1_700_000_000)
		wantScript(t, l, "|(?)FGH", ErrStalled)
		r := &streams.Playlist{Segments: segments("ABCDEF", 0, 2*time.Second, false), First: 100, Window: 3, Endless: true}
		r.Publish(3)
		s.AddHLS("ch3", r)
		l = start(t, options(s, "/ch3.m3u8"))
		for range 3 {
			if _, err := l.Next(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		r.Renumber(1_700_000_000)
		r.Publish(3)
		wantScript(t, l, "|(?)DEF", ErrStalled)
	})
}

func TestHLSEncrypted(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		segs := segments("ABC", 0, 2*time.Second, false)
		segs[1].Encrypted = true
		p := &streams.Playlist{Segments: segs}
		p.Publish(3)
		s.AddHLS("ch1", p)
		wantScript(t, start(t, options(s, "/ch1.m3u8")), "|A", ErrUnsupported)
	})
}

// box is an MP4 box, enough for the checks source makes.
func box(kind, body string) []byte {
	return append([]byte{0, 0, 0, byte(8 + len(body))}, kind+body...)
}

func TestHLSInitSections(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, byteRange := range []bool{false, true} {
			s := streams.NewServer(t)
			init1, init2 := box("ftyp", "1"), box("ftyp", "2")
			var segs []streams.Segment
			for i, init := range [][]byte{init1, init1, init2, init2} {
				segs = append(segs, streams.Segment{Data: slices.Concat(box("moof", fmt.Sprint(i)), box("mdat", "")), Init: init, Duration: 2 * time.Second})
			}
			p := &streams.Playlist{Segments: segs, ByteRange: byteRange}
			p.Publish(4)
			s.AddHLS("ch1", p)
			l := start(t, options(s, "/ch1.m3u8"))
			for i := range segs {
				c, err := l.Next(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(c.Data, segs[i].Data) || !bytes.Equal(c.Init, segs[i].Init) || c.Boundary != (i == 0 || i == 2) {
					t.Errorf("byte range %v, segment %d: %q %q %v", byteRange, i, c.Data, c.Init, c.Boundary)
				}
			}
			if byteRange && !slices.ContainsFunc(s.Requests(), func(r streams.Request) bool { return r.Range != "" }) {
				t.Error("no range requests")
			}
		}
	})
}

func TestRangeFromServerWithoutRanges(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		a, b := streams.Packets(0, false, 'A'), streams.Packets(time.Second, false, 'B')
		s.Handle("/all", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write(slices.Concat(a, b)) }))
		s.Handle("/ch1.m3u8", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-BYTERANGE:%d@0\n#EXTINF:1,\nall\n#EXT-X-BYTERANGE:%d\n#EXTINF:1,\nall\n#EXT-X-ENDLIST\n", len(a), len(b))
		}))
		wantScript(t, start(t, options(s, "/ch1.m3u8")), "|AB", io.EOF)
	})
}

func TestWrongRange(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		a := streams.Packets(0, false, 'A')
		s.Handle("/all", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/*", len(a)-1)) // whatever was asked for
			w.WriteHeader(http.StatusPartialContent)
			w.Write(a)
		}))
		s.Handle("/ch1.m3u8", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-BYTERANGE:%d@0\n#EXTINF:1,\nall\n#EXT-X-BYTERANGE:%d\n#EXTINF:1,\nall\n#EXT-X-ENDLIST\n", len(a), len(a))
		}))
		wantScript(t, start(t, options(s, "/ch1.m3u8")), "|A", io.EOF)
	})
}

func TestEncryptedInitSection(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		s.Handle("/ch1.m3u8", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"k\"\n#EXT-X-MAP:URI=\"i\"\n#EXT-X-KEY:METHOD=NONE\n#EXTINF:1,\na.m4s\n")
		}))
		wantScript(t, start(t, options(s, "/ch1.m3u8")), "", ErrUnsupported)
	})
}

func TestCheckSegment(t *testing.T) {
	t.Parallel()
	ts := streams.Packets(0, false, 'A')
	for name, c := range map[string]struct {
		in   []byte
		init bool
		len  int
		err  error
	}{
		"TS":               {ts, false, len(ts), nil},
		"cut short":        {ts[:len(ts)-1], false, len(ts) - packet, nil},
		"fMP4":             {slices.Concat(box("moof", ""), box("mdat", "x")), true, 17, nil},
		"fMP4, no media":   {box("moof", ""), true, 0, nil},
		"fMP4, cut short":  {slices.Concat(box("moof", ""), box("mdat", "xy")[:9]), true, 0, nil},
		"fMP4, no init":    {box("moof", ""), false, 0, ErrUnsupported},
		"fMP4, own init":   {box("ftyp", ""), false, 0, ErrUnsupported},
		"AAC with ID3":     {[]byte("ID3\x04\x00\x00\x00\x00\x00"), false, 0, ErrUnsupported},
		"ADTS":             {[]byte{0xff, 0xf1, 0, 0, 0, 0, 0, 0}, false, 0, ErrUnsupported},
		"error page":       {[]byte("<html>hunter2</html>"), false, 0, nil},
		"nothing":          {nil, false, 0, nil},
		"one sync byte on": {[]byte{mpegts.SyncByte}, false, 0, nil},
	} {
		got, err := checkSegment(c.in, c.init)
		if len(got) != c.len || (err == nil) != (c.len > 0) || c.err != nil && !errors.Is(err, c.err) || c.err == nil && errors.Is(err, ErrUnsupported) {
			t.Errorf("%s: %d bytes, %v", name, len(got), err)
		}
	}
}

// Variants and audio

func TestPickVariant(t *testing.T) {
	t.Parallel()
	v := func(uri string, bw int64, height int, codecs string) hls.Variant {
		return hls.Variant{URI: uri, Bandwidth: bw, Height: height, Codecs: codecs}
	}
	all := []hls.Variant{
		v("audio", 9_000, 0, "mp4a.40.2"), v("720", 3_000, 720, ""), v("1080low", 5_000, 1080, "avc1,mp4a"), v("1080", 6_000, 1080, ""), v("2160", 20_000, 2160, ""), v("1440", 10_000, 1440, ""),
	}
	for _, c := range []struct {
		vs   []hls.Variant
		max  int
		want string
	}{
		{all, 1080, "1080"},
		{all, 0, "2160"},
		{all, 720, "720"},
		{[]hls.Variant{v("720", 3, 720, ""), v("1088", 6, 1088, "")}, 1080, "1088"},
		{[]hls.Variant{v("720", 3, 720, ""), v("736", 6, 736, "")}, 721, "720"},
		{all[3:], 720, "1080"}, // all too tall: the lowest
		{all[:1], 1080, "audio"},
		{[]hls.Variant{v("a", 1, 0, ""), v("b", 2, 0, "")}, 1080, "b"},
		{[]hls.Variant{v("a", 9, 0, ""), v("b", 2, 576, "")}, 1080, "b"},
	} {
		if got := pickVariant(c.vs, c.max).URI; got != c.want {
			t.Errorf("max %d: %s, want %s", c.max, got, c.want)
		}
	}
}

func TestPickAudio(t *testing.T) {
	t.Parallel()
	r := func(group, uri string, def, auto bool) hls.Rendition {
		return hls.Rendition{Group: group, URI: uri, Default: def, Autoselect: auto}
	}
	v := hls.Variant{URI: "v", AudioGroup: "g"}
	for name, c := range map[string]struct {
		rs      []hls.Rendition
		want    string
		skipped int
	}{
		"default":         {[]hls.Rendition{r("g", "a", false, true), r("g", "b", true, true), r("x", "c", true, true)}, "b", 1},
		"autoselect":      {[]hls.Rendition{r("g", "a", false, false), r("g", "b", false, true)}, "b", 1},
		"first":           {[]hls.Rendition{r("g", "a", false, false), r("g", "b", false, false)}, "a", 1},
		"inside":          {[]hls.Rendition{r("g", "", true, true), r("g", "b", false, true)}, "", 1},
		"the variant":     {[]hls.Rendition{r("g", "v", true, true)}, "", 0},
		"no such group":   {[]hls.Rendition{r("x", "c", true, true)}, "", 0},
		"none in variant": {nil, "", 0},
	} {
		if got, skipped := pickAudio(c.rs, v); got.URI != c.want || skipped != c.skipped {
			t.Errorf("%s: %q, %d skipped", name, got.URI, skipped)
		}
	}
}

// The caller hears when the URL it gave may be out of date.
func TestResolveHearsOfFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		s.Fail("/ch1", 403, 403)
		s.Handle("/ch1", &streams.Relay{Data: streams.Packets(0, false, 'A')})
		o := options(s, "/ch1")
		var heard []bool
		o.Resolve = func(_ context.Context, failed bool) (Target, error) {
			heard = append(heard, failed)
			return Target{URL: s.URL("/ch1")}, nil
		}
		l := start(t, o)
		for len(heard) < 4 {
			l.Next(t.Context())
		}
		if want := []bool{false, true, true, false}; !slices.Equal(heard, want) {
			t.Errorf("heard %v, want %v", heard, want)
		}
	})
}

// master serves a master playlist with one variant and separate audio.
func master(s *streams.Server, video, audio *streams.Playlist) {
	s.Handle("/ch1.m3u8", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="a",NAME="x",DEFAULT=YES,URI="audio.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=2000,RESOLUTION=1280x720,AUDIO="a"
video.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=9000,RESOLUTION=3840x2160,AUDIO="a"
uhd.m3u8
`)
	}))
	s.AddHLS("video", video)
	s.AddHLS("audio", audio)
}

func TestVariantIsPinned(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		p := &streams.Playlist{Segments: segments("ABCDEF", 0, 2*time.Second, false), First: 3}
		p.Publish(3)
		s.AddHLS("sd", p)
		q := &streams.Playlist{Segments: segments("XYZ", 0, 2*time.Second, false)}
		q.Publish(3)
		s.AddHLS("hd", q)
		lists := []string{
			"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1,RESOLUTION=2x576\nsd.m3u8?session=1\n",
			"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2,RESOLUTION=2x720\nhd.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1,RESOLUTION=2x576\nsd.m3u8?session=2\n",
			"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2,RESOLUTION=2x720\nhd.m3u8\n",
		}
		n := 0
		s.Handle("/ch1.m3u8", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, lists[min(n, len(lists)-1)])
			n++
		}))
		l := start(t, options(s, "/ch1.m3u8"))
		wantScript(t, l, "|ABC", ErrStalled)
		p.Publish(3)
		wantScript(t, l, "DEF", io.EOF) // still the variant it began with
		wantScript(t, l, "|(?)XYZ", io.EOF)
		if h := l.Info().Height; h != 720 {
			t.Errorf("now %d", h)
		}
	})
}

// Until the new variant has delivered, the old one's numbers must not be
// taken for its own.
func TestVariantSwitchFails(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		p := &streams.Playlist{Segments: segments("ABC", 0, 2*time.Second, false), First: 3, Endless: true}
		p.Publish(3)
		s.AddHLS("sd", p)
		q := &streams.Playlist{Segments: segments("TUVWXYZ", 0, 2*time.Second, false), First: 3}
		q.Publish(7)
		s.AddHLS("hd", q)
		for i := 4; i < 7; i++ {
			s.Fail(fmt.Sprintf("/hd/%d.seg", i), 503, 503, 503)
		}
		list := "sd"
		s.Handle("/ch1.m3u8", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=%d\n%s.m3u8\n", list[0], list)
		}))
		l := start(t, options(s, "/ch1.m3u8"))
		wantScript(t, l, "|ABC", ErrStalled)
		list = "hd"
		wantScript(t, l, "", io.EOF)
		wantScript(t, l, "|(?)XYZ", io.EOF)
	})
}

func TestSeparateAudio(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	for name, c := range map[string]struct {
		video, audio             string
		audioAt, audioLen        time.Duration
		publishVideo, publishAud int
		dated, packed            bool
		want                     string
	}{
		// Video starts at C (4 s). Audio segments are 3 s long and numbered
		// on their own: b covers 3 to 6 s.
		"by timestamp": {"ABCDEF", "abcd", 0, 3000 * ms, 5, 3, false, false, "|CbDcEdF"},
		"by date":      {"ABCDEF", "abcd", 0, 3000 * ms, 5, 3, true, false, "|CbDcEdF"},
		// Packed audio (bare AAC) is lined up the same way.
		"packed, by timestamp": {"ABCDEF", "abcd", 0, 3000 * ms, 5, 3, false, true, "|CbDcEdF"},
		"packed, by date":      {"ABCDEF", "abcd", 0, 3000 * ms, 5, 3, true, true, "|CbDcEdF"},
		// The audio playlist goes back much further, or only starts later.
		"long audio window": {"ABCDEF", "abcdefghijkl", 0, 1000 * ms, 5, 12, false, false, "|CefDghEijFkl"},
		"late audio":        {"ABCDEF", "bcd", 3000 * ms, 3000 * ms, 3, 1, false, false, "|ABbCDcEdF"},
		"packed, late":      {"ABCDEF", "bcd", 3000 * ms, 3000 * ms, 3, 1, false, true, "|ABbCDcEdF"},
		// Both change over at once; the audio segment before belongs to the
		// old run.
		"discontinuity":         {"ABC|DEF", "abc|def", 0, 2000 * ms, 3, 3, false, false, "|AaBbCc|DdEeFf"},
		"discontinuity, date":   {"ABC|DEF", "abc|def", 0, 2000 * ms, 3, 3, true, false, "|AaBbCc|DdEeFf"},
		"packed, discontinuity": {"ABC|DEF", "abc|def", 0, 2000 * ms, 3, 3, false, true, "|AaBbCc|DdEeFf"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				s := streams.NewServer(t)
				v := &streams.Playlist{Segments: segments(c.video, 0, 2*time.Second, false), First: 100, PerLoad: 1}
				a := &streams.Playlist{Segments: segments(c.audio, c.audioAt, c.audioLen, true), First: 7, PerLoad: 1}
				if c.packed {
					a.Segments = packedSegments(c.audio, c.audioAt, c.audioLen)
				}
				if c.dated {
					date(v.Segments, streams.Start)
					date(a.Segments, streams.Start.Add(c.audioAt))
				}
				v.Publish(c.publishVideo)
				a.Publish(c.publishAud)
				master(s, v, a)
				l := start(t, options(s, "/ch1.m3u8"))
				wantScript(t, l, c.want, io.EOF)
				if i := l.Info(); i != (Info{HLS: true, Height: 720, Bandwidth: 2000, SeparateAudio: true}) {
					t.Errorf("%+v", i)
				}
			})
		})
	}
}

// The timestamps of video and packed audio restart at the same moment, every
// 26.5 hours: the audio stays lined up.
func TestSeparatePackedAudioAcrossTheWrap(t *testing.T) {
	t.Parallel()
	wrap := (1 << 33) * time.Second / 90_000
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		v := &streams.Playlist{Segments: segments("ABCDEF", wrap-5*time.Second, 2*time.Second, false), First: 100, PerLoad: 1}
		a := &streams.Playlist{Segments: packedSegments("abcd", wrap-5*time.Second, 3*time.Second), First: 7, PerLoad: 1}
		v.Publish(5)
		a.Publish(3)
		master(s, v, a)
		wantScript(t, start(t, options(s, "/ch1.m3u8")), "|CbDcEdF", io.EOF)
	})
}

// A packed audio segment without its timestamp goes on after the one before.
func TestSeparatePackedAudioWithoutATimestamp(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		v := &streams.Playlist{Segments: date(segments("ABCDEF", 0, 2*time.Second, false), streams.Start), First: 100, PerLoad: 1}
		a := &streams.Playlist{Segments: date(packedSegments("abcd", 0, 3*time.Second), streams.Start), First: 7, PerLoad: 1}
		a.Segments[2].Data = streams.ADTS(100, 'c')
		v.Publish(5)
		a.Publish(3)
		master(s, v, a)
		wantScript(t, start(t, options(s, "/ch1.m3u8")), "|CbDcEdF", io.EOF)
	})
}

func TestSeparateAudioAfterAHole(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		v := &streams.Playlist{Segments: segments("ABCDE", 0, 2*time.Second, false)}
		a := &streams.Playlist{Segments: segments("abcd", 0, 3*time.Second, true)}
		v.Segments[2].Gap = true
		v.Publish(5)
		a.Publish(4)
		master(s, v, a)
		// D starts at 6 s, where c does; b covered the hole and stays away.
		wantScript(t, start(t, options(s, "/ch1.m3u8")), "|AaBb|(2s)DcEd", io.EOF)
	})
}

func TestSeparateAudioStraddlesABoundary(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		v := &streams.Playlist{Segments: segments("ABCD", 0, 2*time.Second, false)}
		a := &streams.Playlist{Segments: segments("abc", 0, 3*time.Second, true)}
		v.Segments[1].Gap = true // C starts at 4 s, inside b
		v.Publish(4)
		a.Publish(3)
		master(s, v, a)
		wantScript(t, start(t, options(s, "/ch1.m3u8")), "|Aa|(2s)CbDc", io.EOF)
	})
}

func TestSeparateAudioLost(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		v := &streams.Playlist{Segments: segments("ABCDEFGHIJKLMNOPQRST", 0, 2*time.Second, false), PerLoad: 1}
		a := &streams.Playlist{Segments: segments("ab|cdefghijklmnopqrst", 0, 2*time.Second, true), PerLoad: 1}
		v.Publish(3)
		a.Publish(3)
		master(s, v, a)
		got, err := script(t, start(t, options(s, "/ch1.m3u8")))
		if !strings.HasPrefix(got, "|AaBbCD") || !errors.Is(err, errRealign) {
			t.Errorf("%q, %v", got, err)
		}
	})
}

// The audio's first segment is announced as missing, and stays so.
func TestSeparateAudioStartsWithAGap(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, announced := range []bool{true, false} {
			s := streams.NewServer(t)
			v := &streams.Playlist{Segments: segments("ABC", 0, 2*time.Second, false)}
			a := &streams.Playlist{Segments: segments("abc", 0, 2*time.Second, true)}
			a.Segments[0].Gap = announced
			v.Publish(3)
			a.Publish(3)
			master(s, v, a)
			s.Fail("/audio/0.seg", slices.Repeat([]int{404}, 100)...)
			wantScript(t, start(t, options(s, "/ch1.m3u8")), "|ABbCc", io.EOF)
		}
	})
}

// The timestamps of two periods overlap: only the discontinuity sequence
// tells which audio belongs to the video.
func TestSeparateAudioFromAnotherPeriod(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		v := &streams.Playlist{Segments: segments("ABC|DEF", 0, 2*time.Second, false), Window: 1, PerLoad: 1}
		a := &streams.Playlist{Segments: segments("abc|def", 1000*time.Second, 2*time.Second, true), PerLoad: 1}
		v.Publish(4)
		a.Publish(5)
		master(s, v, a)
		wantScript(t, start(t, options(s, "/ch1.m3u8")), "|DdEeFf", io.EOF)
	})
}

// Audio whose time stands still must not be collected for ever.
func TestSeparateAudioStandsStill(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		v := &streams.Playlist{Segments: segments("ABC", 0, 2*time.Second, false)}
		a := &streams.Playlist{PerLoad: 2 * maxAudioSegments}
		for range 2 * maxAudioSegments {
			a.Segments = append(a.Segments, streams.Segment{Data: streams.Packets(0, true, 'a'), Duration: 200 * time.Millisecond})
		}
		v.Publish(3)
		a.Publish(1)
		master(s, v, a)
		wantScript(t, start(t, options(s, "/ch1.m3u8")), "", errRealign)
	})
}

// The audio's end isn't the stream's.
func TestSeparateAudioEndsAtADiscontinuity(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		v := &streams.Playlist{Segments: segments("ABC|DEF", 0, 2*time.Second, false)}
		a := &streams.Playlist{Segments: segments("abc", 0, 2*time.Second, true)}
		v.Publish(6)
		a.Publish(3)
		master(s, v, a)
		wantScript(t, start(t, options(s, "/ch1.m3u8")), "|AaBbCc", errRealign)
	})
}

// Audio numbered anew may have new timestamps too.
func TestSeparateAudioNumberedAnew(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		v := &streams.Playlist{Segments: segments("ABCDEF", 0, 2*time.Second, false), Endless: true}
		a := &streams.Playlist{Segments: segments("abcdef", 0, 2*time.Second, true), Endless: true}
		v.Publish(3)
		a.Publish(3)
		master(s, v, a)
		l := start(t, options(s, "/ch1.m3u8"))
		for range 6 {
			if _, err := l.Next(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		a.Renumber(1_700_000_000)
		v.Publish(3)
		a.Publish(3)
		wantScript(t, l, "", errRealign)
		wantScript(t, l, "|DdEeFf", ErrStalled)
	})
}

// Whatever a channel turns into between two connections, other tracks than
// before start a new run.
func TestChannelChangesKind(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		v := &streams.Playlist{Segments: segments("ABCDEF", 0, 2*time.Second, false)}
		a := &streams.Playlist{Segments: segments("abcdef", 0, 2*time.Second, true)}
		v.Publish(3)
		a.Publish(3)
		s.AddHLS("video", v)
		s.AddHLS("audio", a)
		s.Handle("/ts", &streams.Relay{Data: streams.Packets(0, false, 'T')})
		const variant = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000,AUDIO=\"a\"\nvideo.m3u8\n"
		list := func(body string) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body) })
		}
		s.Handle("/separate", list(variant+`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="a",DEFAULT=YES,URI="audio.m3u8"`))
		s.Handle("/inside", list(variant+`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="a",DEFAULT=YES`))
		path := "/separate"
		o := options(s, "")
		o.Resolve = func(context.Context, bool) (Target, error) { return Target{URL: s.URL(path)}, nil }
		l := start(t, o)
		wantScript(t, l, "|AaBbCc", ErrStalled)
		path = "/inside"
		v.Publish(1)
		wantScript(t, l, "|D", ErrStalled)
		// On its own the playlist has other numbers: 3 isn't D's successor.
		path = "/alone.m3u8"
		w := &streams.Playlist{Segments: segments("UVWXYZ", 0, 2*time.Second, false), Endless: true}
		w.Publish(6)
		s.AddHLS("alone", w)
		wantScript(t, l, "|(?)XYZ", ErrStalled)
		path = "/ts"
		wantScript(t, l, "|(?)T", io.EOF)
		path = "/inside"
		v.Publish(2)
		wantScript(t, l, "|(?)DEF", io.EOF)
	})
}

// A segment handed over must not stay in memory while the next one is
// awaited: they can be 100 MB.
func TestHandedOverChunksAreReleased(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		v := &streams.Playlist{Segments: segments("ABC", 0, 2*time.Second, false), PerLoad: 1}
		a := &streams.Playlist{Segments: segments("abc", 0, 2*time.Second, true), PerLoad: 1}
		v.Publish(1)
		a.Publish(1)
		master(s, v, a)
		l := start(t, options(s, "/ch1.m3u8"))
		if _, err := l.Next(t.Context()); err != nil {
			t.Fatal(err)
		}
		h := l.conn.(*hlsReader)
		if h.since.data != nil {
			t.Error("the run's first video segment is kept")
		}
		ready := []Chunk{{Data: []byte("segment")}}
		h.ready = ready
		if c, err := h.next(t.Context()); c.Data == nil || err != nil || ready[0].Data != nil {
			t.Errorf("a segment is kept, or not handed over: %v, %v", c, err)
		}
	})
}
