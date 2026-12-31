package recorder

import (
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/ffmpeg"
	"github.com/ralph/fibre-recorder/internal/subtitles"
	"github.com/ralph/fibre-recorder/internal/testutil/streams"
)

// subtitled serves a and then b as HLS, with a cue in the middle second of
// each segment, whose text is the segment's number. Their clock is ten
// periods ahead of the video's, and starts over on the way.
func subtitled(t *testing.T, s *streams.Server, a, b streams.Media) {
	t.Helper()
	var video, text []streams.Segment
	for part, m := range []streams.Media{a, b} {
		if m.Length == 0 {
			continue
		}
		segments := m.HLS(t)
		start := int64(math.Round(streams.First(t, slices.Concat(segments[0].Init, segments[0].Data), "v").Seconds() * 90_000))
		for i, seg := range segments {
			seg.Discontinuity = part > 0 && i == 0
			video = append(video, seg)
			local := 265 * time.Hour
			if len(text) >= 6 {
				local = 7 * time.Minute
			}
			at := local + time.Duration(i)*2*time.Second + 500*time.Millisecond
			body := fmt.Appendf(nil, "WEBVTT\nX-TIMESTAMP-MAP=LOCAL:%s,MPEGTS:%d\n\n", stamp(local), start&(1<<33-1))
			body = subtitles.AppendCue(body, subtitles.Cue{Start: at, End: at + time.Second, Settings: "line:80%", Text: "<c.yellow>" + strconv.Itoa(len(text)) + "</c>"})
			text = append(text, streams.Segment{Data: body, Duration: 2 * time.Second, Discontinuity: seg.Discontinuity})
		}
	}
	vp := &streams.Playlist{Segments: video, First: 4000, PerLoad: 1, Endless: true}
	tp := &streams.Playlist{Segments: text, First: 7, PerLoad: 1, Endless: true}
	vp.Publish(6)
	tp.Publish(8)
	s.AddHLS("video", vp)
	s.AddHLS("text", tp)
	s.Handle("/ch1.m3u8", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("#EXTM3U\n#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"s\",NAME=\"Deutsch\",LANGUAGE=\"de\",DEFAULT=YES,URI=\"/text.m3u8\"\n" +
			"#EXT-X-STREAM-INF:BANDWIDTH=1000000,RESOLUTION=320x180,SUBTITLES=\"s\"\n/video.m3u8\n"))
	}))
}

func stamp(d time.Duration) string {
	s := int(d.Seconds())
	return fmt.Sprintf("%02d:%02d:%02d.000", s/3600, s/60%60, s%60)
}

func readSubtitles(t *testing.T, r Run) []subtitles.Cue {
	t.Helper()
	if len(r.Subtitles) != 1 || r.Subtitles[0].Info != (subtitles.Info{Name: "Deutsch", Language: "de"}) {
		t.Fatalf("run %d has the subtitles %+v", r.Number, r.Subtitles)
	}
	b, err := os.ReadFile(filepath.Join(r.Dir, r.Subtitles[0].File))
	if err != nil {
		t.Fatal(err)
	}
	f, err := subtitles.Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	return f.Cues
}

// firstSegment is the number of the first video segment ffmpeg loaded.
func firstSegment(t *testing.T, s *streams.Server) int {
	t.Helper()
	for _, r := range s.Requests() {
		if n, ok := strings.CutSuffix(r.Path, ".seg"); ok && strings.HasPrefix(n, "/video/") {
			i, err := strconv.Atoi(strings.TrimPrefix(n, "/video/"))
			if err != nil {
				t.Fatal(err)
			}
			return i
		}
	}
	t.Fatal("no video was loaded")
	return 0
}

// TestLiveSubtitles checks that each cue is where its segment's pictures
// are: with a clock that starts over, and one that jumps with the format.
func TestLiveSubtitles(t *testing.T) {
	t.Parallel()
	near := ffmpeg.Wrap - 14*time.Second // it starts over in the sixth segment
	for name, c := range map[string]struct {
		a, b streams.Media
	}{
		"one format":            {a: streams.Media{Length: 40 * time.Second, Offset: near}},
		"fMP4":                  {a: streams.Media{Length: 40 * time.Second, Offset: near, FMP4: true}},
		"another, further on":   {streams.Media{Length: 12 * time.Second}, streams.Media{Length: 30 * time.Second, Size: "640x360", Offset: time.Hour}},
		"another, further back": {streams.Media{Length: 12 * time.Second, Offset: 90 * time.Second}, streams.Media{Length: 30 * time.Second, Size: "640x360", Offset: 60 * time.Second}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := streams.NewServer(t)
			subtitled(t, s, c.a, c.b)
			dir, res, events := captureLive(t, s, "/ch1.m3u8", 12*time.Second)
			if res.Outcome != Completed || slices.Contains(events, SubtitlesMissing) {
				t.Errorf("result %+v, events %v", res, events)
			}
			runs, err := LoadRuns(dir)
			if err != nil {
				t.Fatal(err)
			}
			// There's no gap, so a cue's place follows from its number. A
			// format change may take a run more than it needs.
			first, sum := firstSegment(t, s), 0.0
			var got []int
			for i, r := range runs {
				if d := r.StartedAt.Sub(runs[0].StartedAt).Seconds() - sum; math.Abs(d) > 0.3 {
					t.Errorf("run %d starts %v s late", r.Number, d)
				}
				for _, q := range readSubtitles(t, r) {
					n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(q.Text, "<c.yellow>"), "</c>"))
					if err != nil {
						t.Fatal(err)
					}
					want := max(0, float64(n-first)*2+0.5-sum)
					if q.Settings != "line:80%" || math.Abs(q.Start.Seconds()-want) > 0.1 {
						t.Errorf("run %d: %+v, want it at %v", r.Number, q, want)
					}
					if len(got) == 0 || got[len(got)-1] != n { // else it goes on in this run
						got = append(got, n)
					}
				}
				if i > 0 && SameFormat(runs[0].Tracks, r.Tracks) != (c.b.Length == 0) {
					t.Errorf("run %d has the tracks %+v", r.Number, r.Tracks)
				}
				sum += r.Duration().Seconds()
			}
			for i, n := range got {
				if n != first+i {
					t.Fatalf("got the cues %v, want them from %d on", got, first)
				}
			}
			if len(got) < int(sum)/2-1 || c.b.Length > 0 && len(runs) < 2 {
				t.Errorf("%d runs of %v s with the cues %v", len(runs), sum, got)
			}
		})
	}
}

// Whatever is wrong with the subtitles, the pictures don't wait for them.
func TestLiveSubtitlesBroken(t *testing.T) {
	t.Parallel()
	for name, h := range map[string]http.HandlerFunc{
		"hanging playlist": func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
		"no playlist":      func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "gone", http.StatusNotFound) },
		"hanging segments": func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, ".seg") {
				<-r.Context().Done()
			}
			w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n/text/x.seg\n"))
		},
		"encrypted": func(w http.ResponseWriter, _ *http.Request) {
			w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-KEY:METHOD=AES-128,URI=\"k\"\n#EXTINF:2,\n/text/x.seg\n"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := streams.NewServer(t)
			subtitled(t, s, streams.Media{Length: 30 * time.Second}, streams.Media{})
			s.Handle("GET /text.m3u8", h)
			s.Handle("GET /text/x.seg", h)
			dir, res, events := captureLive(t, s, "/ch1.m3u8", 6*time.Second)
			if res.Outcome != Completed || res.Duration < 6*time.Second {
				t.Errorf("result %+v", res)
			}
			runs, err := LoadRuns(dir)
			if err != nil || len(runs) != 1 || runs[0].Subtitles != nil {
				t.Fatalf("runs %+v, %v", runs, err)
			}
			if name == "encrypted" && !slices.Contains(events, SubtitlesMissing) {
				t.Errorf("events %v", events)
			}
		})
	}
}

// cue is one at whole seconds.
func cue(from, to int, text string) subtitles.Cue {
	return subtitles.Cue{Start: time.Duration(from) * time.Second, End: time.Duration(to) * time.Second, Text: text}
}

// TestPlace checks what a track gives out as the pictures go on: their time
// is 100 s behind the stream's clock, and from 60 s on 50 s.
func TestPlace(t *testing.T) {
	clock := ffmpeg.Clock{{Out: 0, Source: 100 * time.Second}, {Out: 60 * time.Second, Source: 110 * time.Second}}
	for _, c := range []struct {
		name  string
		cues  []subtitles.Cue
		comes int // where the pictures are then
		want  string
		lost  bool
	}{
		{"a long one next to a short one", []subtitles.Cue{cue(100, 145, "a"), cue(125, 127, "b"), cue(141, 142, "c")}, 20, "30 b 25-27, 45 a 0-45, 45 c 41-42, ", false},
		{"until further notice", []subtitles.Cue{cue(121, 99999, "a")}, 20, "400 a 21-400, ", false},
		{"before the start, and a jump back", []subtitles.Cue{cue(70, 71, "a"), cue(119, 120, "b")}, 20, "30 a -30--29, 30 b 19-20, ", false},
		{"behind a jump back", []subtitles.Cue{cue(149, 150, "a"), cue(112, 113, "b")}, 50, "60 a 49-50, 64 b 62-63, ", false},
		{"another clock", []subtitles.Cue{cue(5000, 5001, "a")}, 20, "", true},
	} {
		track := &captionTrack{arrived: make(chan *subtitles.File, 1), last: -beforeStart}
		track.arrived <- &subtitles.File{Cues: c.cues}
		got := ""
		for _, at := range []int{30, 45, 60, 62, 64, 200, 400} {
			if at > c.comes {
				track.take(time.Duration(c.comes) * time.Second)
			}
			known := clock
			if at < 62 {
				known = clock[:1]
			}
			for _, q := range track.place(known, time.Duration(at)*time.Second, false, func(subtitles.Cue) bool { return true }) {
				got += fmt.Sprintf("%d %s %v-%v, ", at, q.Text, q.Start.Seconds(), q.End.Seconds())
			}
		}
		if got != c.want || track.lost != c.lost || len(track.held) > 0 {
			t.Errorf("%s: got %q (lost %t), want %q", c.name, got, track.lost, c.want)
		}
	}
}

// TestSubtitlesAfterFailedRun checks that cues don't wait for a run that
// never started, and go to the runs they are shown in.
func TestSubtitlesAfterFailedRun(t *testing.T) {
	newRun := func(n int, proc ffmpeg.Process) *run {
		r := &run{Run: Run{Number: n, Dir: t.TempDir(), Manifest: Manifest{Segments: []Segment{{}}}}, proc: proc}
		return r
	}
	one, failed, two := newRun(1, &fakeProcess{}), newRun(2, nil), newRun(3, &fakeProcess{})
	track := &captionTrack{Info: subtitles.Info{Name: "x"}, arrived: make(chan *subtitles.File, 1), last: -beforeStart}
	track.arrived <- &subtitles.File{Style: "STYLE\na\n\n", Cues: []subtitles.Cue{cue(8, 14, "a")}}
	l := &loop{cur: two}
	cut := &cutting{end: 20 * time.Second, proc: &fakeCutter{clock: ffmpeg.Clock{{}}}, captions: &captions{
		tracks: []*captionTrack{track}, spans: []span{{one, 0}, {failed, 10 * time.Second}, {two, 12 * time.Second}},
	}}
	l.placeSubtitles(cut, false)
	for r, want := range map[*run]string{one: "00:00:08.000 --> 00:00:10.000", failed: "", two: "00:00:00.000 --> 00:00:02.000"} {
		b, _ := os.ReadFile(filepath.Join(r.Dir, "subtitles-1.vtt"))
		if want != "" {
			want = string(subtitles.Header("STYLE\na\n\n")) + want + "\na\n\n"
		}
		if string(b) != want {
			t.Errorf("run %d has %q", r.Number, b)
		}
		if want != "" {
			if err := tidy(r.Dir, r.Manifest); err != nil {
				t.Error(err)
			}
			if _, err := os.Stat(filepath.Join(r.Dir, "subtitles-1.vtt")); err != nil {
				t.Errorf("tidying up deleted them: %v", err)
			}
		}
	}
}
