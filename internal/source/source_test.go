package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/egress"
	"fibre-recorder/internal/hls"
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
// Packets segment, "|" before a boundary and "(?)" before one with an
// unknown gap.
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

// MPEG-TS

func TestTSJoinsMidPacket(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		data := bytes.Repeat(streams.Packets(0, false, 'A'), 200)
		s.Handle("/ch1", &streams.Relay{Data: data, Join: 1000, Chunk: 10_000})
		l := start(t, options(s, "/ch1"))
		media, chunks := record(t, l)
		for i, c := range chunks {
			if c.Boundary != (i == 0) || c.GapUnknown || len(c.Data)%packet != 0 || len(c.Data) > maxChunk {
				t.Fatalf("chunk %d: boundary %v, %d bytes", i, c.Boundary, len(c.Data))
			}
		}
		got := media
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
		got := media
		for i := 0; i < len(got); i += packet {
			if got[i] != syncByte {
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
		for _, path := range []string{"/ch1", "/ch2.m3u8"} { // HLS: after the hand-over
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

// HLS

// handOver connects and returns the chunk that hands the stream over to
// ffmpeg. The connection has nothing more after it.
func handOver(t *testing.T, l *Live) Chunk {
	t.Helper()
	c, err := l.Next(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if c.Playlist == nil || c.Data != nil {
		t.Fatalf("no hand-over: %+v", c)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if _, err := l.Next(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("after the hand-over: %v", err)
	}
	return c
}

func TestHLSHandOver(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		video := &streams.Playlist{Segments: segments("ABCDE", 0, 2*time.Second, false), Endless: true}
		video.Publish(5)
		audio := &streams.Playlist{Segments: segments("abcde", 0, 2*time.Second, true), Endless: true}
		audio.Publish(5)
		s.AddHLS("video", video)
		s.AddHLS("audio", audio)
		s.Handle("/ch1.m3u8", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="a",NAME="x",LANGUAGE="deu",DEFAULT=YES,URI="audio.m3u8?token=hunter2"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="a",NAME="y",LANGUAGE="eng",URI="other.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=2000,RESOLUTION=1280x720,AUDIO="a"
video.m3u8?token=hunter2
#EXT-X-STREAM-INF:BANDWIDTH=9000,RESOLUTION=3840x2160,AUDIO="a"
uhd.m3u8
`)
		}))
		l := start(t, options(s, "/ch1.m3u8"))
		c := handOver(t, l)
		want := `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="audio",DEFAULT=YES,AUTOSELECT=YES,LANGUAGE="deu",URI="http://iptv.example.invalid/audio.m3u8?token=hunter2"
#EXT-X-STREAM-INF:BANDWIDTH=2000,AUDIO="audio"
http://iptv.example.invalid/video.m3u8?token=hunter2
`
		if string(c.Playlist) != want {
			t.Errorf("handed over\n%s\nwant\n%s", c.Playlist, want)
		}
		if !c.Boundary || c.GapUnknown || c.Behind != 6*time.Second || c.Header.Get("User-Agent") != "channel-ua" {
			t.Errorf("%+v", c)
		}
		if i := l.Info(); i != (Info{HLS: true, Height: 720, Bandwidth: 2000, SkippedAudio: 1}) {
			t.Errorf("%+v", i)
		}
		if n := s.Count("/video/0.seg") + s.Count("/audio/0.seg"); n != 0 {
			t.Errorf("%d segments loaded: that's ffmpeg's", n)
		}
		// The next connection knows that something may be missing.
		if c := handOver(t, l); !c.GapUnknown {
			t.Errorf("%+v", c)
		}
	})
}

func TestHLSMediaPlaylist(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		live := &streams.Playlist{Segments: segments("ABCDE", 0, 2*time.Second, false), Endless: true}
		live.Publish(2)
		s.AddHLS("live", live)
		over := &streams.Playlist{Segments: segments("ABC", 0, 2*time.Second, false)}
		over.Publish(3)
		s.AddHLS("over", over)
		c := handOver(t, start(t, options(s, "/live.m3u8")))
		want := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nhttp://iptv.example.invalid/live.m3u8?token=hunter2\n"
		if string(c.Playlist) != want || c.Behind != 4*time.Second || c.HTTPS {
			t.Errorf("%q, %v behind, HTTPS %v", c.Playlist, c.Behind, c.HTTPS)
		}
		// A finished stream is read from its start.
		if c := handOver(t, start(t, options(s, "/over.m3u8"))); c.Behind != 0 {
			t.Errorf("%v behind", c.Behind)
		}
	})
}

// ffmpeg is allowed HTTPS only where a playlist needs it.
func TestUsesHTTPS(t *testing.T) {
	for list, want := range map[string]bool{
		"/a.ts":                    false,
		"https://cdn.example/a.ts": true,
		"#EXT-X-MAP:URI=\"https://cdn.example/init.mp4\"\n/a.mp4": true,
	} {
		base, _ := url.Parse("http://tv.example/live.m3u8")
		p, err := parsePlaylist([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n"+list+"\n"), base)
		if err != nil {
			t.Fatal(err)
		}
		if got := usesHTTPS(p); got != want {
			t.Errorf("%q: %v", list, got)
		}
	}
	base, _ := url.Parse("https://tv.example/live.m3u8")
	p, _ := parsePlaylist([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n/a.ts\n"), base)
	if !usesHTTPS(p) {
		t.Error("a playlist loaded over HTTPS")
	}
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
		s.Handle("/master.m3u8", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nch1.m3u8\n")
		}))
		for _, path := range []string{"/ch1.m3u8", "/master.m3u8"} {
			if _, err := start(t, options(s, path)).Next(t.Context()); !errors.Is(err, ErrUnsupported) {
				t.Errorf("%s: %v", path, err)
			}
		}
	})
}

func TestHandOverRefusesQuotes(t *testing.T) {
	if _, err := handover(`http://tv.example/a"b.m3u8`, "", 1, ""); !errors.Is(err, ErrUnsupported) {
		t.Errorf("%v", err)
	}
	b, err := handover("http://tv.example/v.m3u8", "http://tv.example/a.m3u8", 0, `de"u`)
	if err != nil || strings.Contains(string(b), "LANGUAGE") {
		t.Errorf("%q, %v", b, err)
	}
}

// The variant recorded so far stays as long as it's there.
func TestVariantIsPinned(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		for _, name := range []string{"sd", "hd"} {
			p := &streams.Playlist{Segments: segments("ABC", 0, 2*time.Second, false), Endless: true}
			p.Publish(3)
			s.AddHLS(name, p)
		}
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
		for _, want := range []string{"sd.m3u8?session=1", "sd.m3u8?session=2", "hd.m3u8"} {
			if c := handOver(t, l); !strings.Contains(string(c.Playlist), want) {
				t.Errorf("%s, want %s", c.Playlist, want)
			}
		}
	})
}

// Whatever a channel turns into between two connections, it's a new
// connection: a new run.
func TestChannelChangesKind(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		v := &streams.Playlist{Segments: segments("ABC", 0, 2*time.Second, false), Endless: true}
		v.Publish(3)
		s.AddHLS("video", v)
		s.Handle("/ts", &streams.Relay{Data: streams.Packets(0, false, 'T')})
		path := "/video.m3u8"
		o := options(s, "")
		o.Resolve = func(context.Context, bool) (Target, error) { return Target{URL: s.URL(path)}, nil }
		l := start(t, o)
		handOver(t, l)
		path = "/ts"
		wantScript(t, l, "|(?)T", io.EOF)
		if l.Info().HLS {
			t.Error("still HLS")
		}
		path = "/video.m3u8"
		if c := handOver(t, l); !c.GapUnknown || !l.Info().HLS {
			t.Errorf("%+v", c)
		}
	})
}
