package recorder

import (
	"context"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/clock"
	"github.com/ralph/fibre-recorder/internal/ffmpeg"
	"github.com/ralph/fibre-recorder/internal/fsutil"
	"github.com/ralph/fibre-recorder/internal/source"
	"github.com/ralph/fibre-recorder/internal/testutil/streams"
)

// captureLive records a path of s for a while, with the real ffmpeg, source
// and clock.
func captureLive(t *testing.T, s *streams.Server, path string, window time.Duration) (dir string, res Result, events []EventKind) {
	t.Helper()
	streams.NeedFFmpeg(t)
	tools, err := ffmpeg.Find(clock.Real{})
	if err != nil {
		t.Fatal(err)
	}
	dir = t.TempDir()
	proxy, err := s.Client().Proxy()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { proxy.Close() })
	r := &Recorder{Runner: tools, Clock: clock.Real{}, Log: slog.New(slog.NewTextHandler(t.Output(), nil)), Free: fsutil.Free, Tolerance: 10 * time.Second, Proxy: proxy, Fetch: s.Client()}
	now := time.Now()
	c := r.Start(t.Context(), Job{
		Dir: dir, Start: now, End: now.Add(window),
		Source: source.New(source.Options{Fetch: s.Client(), Clock: clock.Real{}, Resolve: func(context.Context, bool) (source.Target, error) {
			return source.Target{URL: s.URL(path), Header: http.Header{}}, nil
		}}),
		Event: func(e Event) { events = append(events, e.Kind) },
	})
	<-c.Done()
	return dir, c.Result(), events
}

// probeRun decodes a run and returns its video frames, and codec and size or
// channels per track.
func probeRun(t *testing.T, r Run) (frames int, tracks string) {
	t.Helper()
	media := runMedia(t, r)
	return streams.Frames(t, media), streams.Tracks(t, media)
}

// runMedia is a run's init section and segments, in one piece.
func runMedia(t *testing.T, r Run) []byte {
	t.Helper()
	media, err := os.ReadFile(filepath.Join(r.Dir, ffmpeg.InitFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range r.Segments {
		b, err := os.ReadFile(filepath.Join(r.Dir, s.Name))
		if err != nil {
			t.Fatal(err)
		}
		media = append(media, b...)
	}
	return media
}

// firstTimes is when the video and the audio of a run start, in seconds. It
// goes by their second and third frame: ffmpeg moves the very first one to
// the start of the run.
func firstTimes(t *testing.T, r Run) (video, audio float64) {
	t.Helper()
	media, err := os.ReadFile(filepath.Join(r.Dir, ffmpeg.InitFile))
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(r.Dir, r.Segments[0].Name))
	if err != nil {
		t.Fatal(err)
	}
	var times [2][]float64 // by stream
	for line := range strings.Lines(streams.FFprobe(t, append(media, b...), "-show_entries", "packet=stream_index,pts_time", "-of", "csv=p=0")) {
		index, at, _ := strings.Cut(strings.TrimSpace(line), ",")
		i, err := strconv.Atoi(index)
		f, err2 := strconv.ParseFloat(at, 64)
		if err != nil || err2 != nil || i > 1 {
			t.Fatalf("ffprobe: %q", line)
		}
		times[i] = append(times[i], f)
	}
	start := func(ts []float64) float64 {
		if len(ts) < 3 {
			t.Fatalf("%d frames", len(ts))
		}
		slices.Sort(ts)
		return ts[1] - (ts[2] - ts[1])
	}
	return start(times[0]), start(times[1])
}

func TestLiveTS(t *testing.T) {
	t.Parallel()
	a := streams.Media{Length: 10 * time.Second}.TS(t)
	b := streams.Media{Length: 10 * time.Second, Size: "640x360", Audio: "mp2"}.TS(t)
	s := streams.NewServer(t)
	// Four times as fast as live (faster, and a slow machine under load
	// falls behind), and cut in the first half: far enough from the change
	// that the start of the next connection, which tells the formats,
	// doesn't reach it (decision 42h).
	s.Handle("/ch1", &streams.Relay{Data: slices.Concat(a, b), Chunk: len(a) / 50, Interval: 50 * time.Millisecond, DropAfter: len(a) / 4, Join: 1000})
	dir, res, events := captureLive(t, s, "/ch1", 10*time.Second)
	if res.Outcome != Completed || res.Duration < 16*time.Second {
		t.Errorf("result %+v", res)
	}
	for _, want := range []EventKind{Started, Reconnected, PartStarted, AudioConverted} {
		if !slices.Contains(events, want) {
			t.Errorf("no %s in %v", want, events)
		}
	}
	runs, err := LoadRuns(dir)
	if err != nil || len(runs) != 3 {
		t.Fatalf("%d runs, %v", len(runs), err)
	}
	if !SameFormat(runs[0].Tracks, runs[1].Tracks) || SameFormat(runs[1].Tracks, runs[2].Tracks) {
		t.Errorf("formats %+v", runs)
	}
	total := 0
	for i, want := range []string{"h264 320 aac 2", "h264 320 aac 2", "h264 640 aac 2"} {
		frames, tracks := probeRun(t, runs[i])
		total += frames
		if tracks != want {
			t.Errorf("run %d: %s, want %s", i+1, tracks, want)
		}
	}
	// A picture group is lost at the start and one at the cut.
	if total < 440 || total > 500 {
		t.Errorf("%d frames", total)
	}
}

// TestLiveHLS has ffmpeg read HLS through the egress proxy: muxed or with
// separate audio, in MPEG-TS, fMP4, byte ranges or packed audio.
func TestLiveHLS(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		media     streams.Media
		separate  bool // audio of its own, in 3 s segments
		byteRange bool
		tracks    string
	}{
		"TS":                    {media: streams.Media{}, tracks: "h264 320 aac 2"},
		"fMP4":                  {media: streams.Media{FMP4: true}, tracks: "h264 320 aac 2"},
		"byte ranges":           {media: streams.Media{FMP4: true}, byteRange: true, tracks: "h264 320 aac 2"},
		"HEVC":                  {media: streams.Media{FMP4: true, Video: "libx265"}, tracks: "hevc 320 aac 2"},
		"separate audio":        {separate: true, tracks: "h264 320 aac 2"},
		"separate fMP4 audio":   {media: streams.Media{FMP4: true}, separate: true, tracks: "h264 320 aac 2"},
		"separate packed audio": {media: streams.Media{Packed: true}, separate: true, tracks: "h264 320 aac 2"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := streams.NewServer(t)
			m := c.media
			m.Length = 20 * time.Second
			if !c.separate {
				p := &streams.Playlist{Segments: m.HLS(t), First: 4000, PerLoad: 1, Endless: true, ByteRange: c.byteRange}
				p.Publish(7)
				s.AddHLS("ch1", p)
			} else {
				v, a := m, m
				v.Audio, v.Packed = "none", false
				a.Video, a.Segment = "none", 3*time.Second
				vp := &streams.Playlist{Segments: v.HLS(t), First: 4000, PerLoad: 1, Endless: true}
				ap := &streams.Playlist{Segments: a.HLS(t), First: 12, PerLoad: 1, Endless: true}
				vp.Publish(7)
				ap.Publish(4)
				s.AddHLS("video", vp)
				s.AddHLS("audio", ap)
				s.Handle("/ch1.m3u8", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Write([]byte("#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"one\",DEFAULT=YES,URI=\"/audio.m3u8\"\n" +
						"#EXT-X-STREAM-INF:BANDWIDTH=1000000,RESOLUTION=320x180,AUDIO=\"a\"\n/video.m3u8\n"))
				}))
			}
			dir, res, _ := captureLive(t, s, "/ch1.m3u8", 6*time.Second)
			if res.Outcome != Completed || res.Duration < 6*time.Second {
				t.Errorf("result %+v", res)
			}
			runs, err := LoadRuns(dir)
			if err != nil || len(runs) != 1 {
				t.Fatalf("%d runs, %v", len(runs), err)
			}
			frames, tracks := probeRun(t, runs[0])
			if want := runs[0].Duration().Seconds() * 25; math.Abs(float64(frames)-want) > 2 || tracks != c.tracks {
				t.Errorf("%d frames, want %v; %s", frames, want, tracks)
			}
			// Sound and picture keep the source's times. Muxed, they start
			// together. Separate, each starts with a segment three from the
			// live edge: the source's segments start at whole seconds,
			// audio up to 16 ms later.
			video, audio := firstTimes(t, runs[0])
			apart := video - audio
			if !c.separate && math.Abs(apart) > 0.1 || c.separate && (apart < -0.1 || apart > 6 || math.Abs(apart-math.Round(apart)) > 0.03) {
				t.Errorf("video starts at %v s, audio at %v s", video, audio)
			}
			for _, r := range s.Requests() {
				if r.UserAgent != "fibre-recorder-test" {
					t.Errorf("user agent %q", r.UserAgent)
				}
			}
		})
	}
}

// decodeErrors decodes a run's audio and counts what ffmpeg complains about.
func decodeErrors(t *testing.T, r Run) int {
	t.Helper()
	file := filepath.Join(t.TempDir(), "run.mp4")
	if err := os.WriteFile(file, runMedia(t, r), 0o600); err != nil {
		t.Fatal(err)
	}
	out, _ := exec.Command("ffmpeg", "-hide_banner", "-v", "error", "-i", file, "-map", "0:a", "-f", "null", "-").CombinedOutput()
	return strings.Count(string(out), "\n")
}

// TestLiveFormatChanges records streams whose format changes on the way, in
// one connection (decision 42h): each format gets a run of its own, and
// its sound decodes.
func TestLiveFormatChanges(t *testing.T) {
	t.Parallel()
	ten := streams.Media{Length: 10 * time.Second}
	for name, c := range map[string]struct {
		a, b streams.Media
		want []string
		// Stage A starting again loses what came in a tick: faster than
		// live, seconds.
		restarts bool
	}{
		"5.1 sound":   {ten, streams.Media{Length: 10 * time.Second, Channels: 6}, []string{"h264 320 aac 2", "h264 320 aac 6"}, false},
		"Dolby added": {ten, streams.Media{Length: 10 * time.Second, Dolby: true}, []string{"h264 320 aac 2", "h264 320 aac 2 ac3 2"}, false},
		"bigger":      {ten, streams.Media{Length: 10 * time.Second, Size: "640x360"}, []string{"h264 320 aac 2", "h264 640 aac 2"}, false},
		// The codec changes on the same PID, after stage A has started.
		"MP2 to AAC":    {streams.Media{Length: 10 * time.Second, Audio: "mp2"}, ten, []string{"h264 320 aac 2", "h264 320 aac 2"}, true},
		"H.264 to HEVC": {ten, streams.Media{Length: 10 * time.Second, Video: "libx265"}, []string{"h264 320 aac 2", "hevc 320 aac 2"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := streams.NewServer(t)
			data := slices.Concat(c.a.TS(t), c.b.TS(t))
			// Two and a half times as fast as live: faster, and a slow
			// machine under load starts the second run only after the
			// second half has gone by.
			s.Handle("/ch1", &streams.Relay{Data: data, Chunk: len(data) / 100, Interval: 80 * time.Millisecond})
			dir, res, events := captureLive(t, s, "/ch1", 10*time.Second)
			if res.Outcome == Failed {
				t.Fatalf("result %+v", res)
			}
			if !slices.Contains(events, PartStarted) {
				t.Errorf("no part_started in %v", events)
			}
			runs, err := LoadRuns(dir)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			total := 0
			for _, r := range runs {
				frames, tracks := probeRun(t, r)
				total += frames
				got = append(got, tracks)
				// A picture group's worth of sound may be cut in the
				// wrong place at a change: about 50 AAC frames.
				if n := decodeErrors(t, r); n > 60 {
					t.Errorf("run %d: %d decoding errors", r.Number, n)
				}
				media := runMedia(t, r)
				if v, a := streams.Last(t, media, "v"), streams.Last(t, media, "a"); (v - a).Abs() > 300*time.Millisecond {
					t.Errorf("run %d: the pictures end at %v, the sound at %v", r.Number, v, a)
				}
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("runs %q, want %q", got, c.want)
			}
			// What comes before the first keyframe, and a picture group
			// where stage A starts again, plus what comes in while it does:
			// more on a busy machine.
			least := 440
			if c.restarts {
				least = 250
			}
			if total < least || total > 500 {
				t.Errorf("%d frames", total)
			}
		})
	}
}

// A hole in the sound stays a hole: the sound after it stays with its
// pictures.
func TestLiveSoundHole(t *testing.T) {
	t.Parallel()
	s := streams.NewServer(t)
	data := streams.Media{Length: 16 * time.Second, Hole: [2]time.Duration{5 * time.Second, 8 * time.Second}}.TS(t)
	s.Handle("/ch1", &streams.Relay{Data: data, Chunk: len(data) / 80, Interval: 50 * time.Millisecond})
	dir, res, _ := captureLive(t, s, "/ch1", 6*time.Second)
	if res.Outcome == Failed {
		t.Fatalf("result %+v", res)
	}
	runs, err := LoadRuns(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 {
		t.Fatalf("%d runs", len(runs))
	}
	media := runMedia(t, runs[0])
	if v, a := streams.Last(t, media, "v"), streams.Last(t, media, "a"); (v - a).Abs() > 300*time.Millisecond {
		t.Errorf("the pictures end at %v, the sound at %v", v, a)
	}
}

// TestLiveLATM records sound that most pieces don't tell the format of: a
// keyframe every 0.2 s, and LATM's format every 20 frames, 0.43 s. It's one
// run all the same, without a gap.
func TestLiveLATM(t *testing.T) {
	t.Parallel()
	s := streams.NewServer(t)
	data := streams.Media{Length: 16 * time.Second, LATM: true, GOP: 5}.TS(t)
	if tracks := streams.Tracks(t, data); tracks != "h264 320 aac_latm 2" {
		t.Fatalf("the stream has %s", tracks)
	}
	s.Handle("/ch1", &streams.Relay{Data: data, Chunk: len(data) / 80, Interval: 50 * time.Millisecond})
	dir, res, events := captureLive(t, s, "/ch1", 6*time.Second)
	if res.Outcome != Completed || !slices.Contains(events, AudioConverted) {
		t.Errorf("result %+v, events %v", res, events)
	}
	runs, err := LoadRuns(dir)
	if err != nil || len(runs) != 1 {
		t.Fatalf("%d runs, %v", len(runs), err)
	}
	// 16 s at 25 pictures a second: one picture group of 0.2 s may be lost
	// at the start, and a busy machine falls behind.
	if frames, tracks := probeRun(t, runs[0]); frames < 360 || tracks != "h264 320 aac 2" {
		t.Errorf("%d frames, tracks %s", frames, tracks)
	}
	if media := runMedia(t, runs[0]); (streams.Last(t, media, "v") - streams.Last(t, media, "a")).Abs() > 300*time.Millisecond {
		t.Error("the sound ends apart from the pictures")
	}
}

func TestLiveRadio(t *testing.T) {
	t.Parallel()
	s := streams.NewServer(t)
	data := streams.Media{Length: 10 * time.Second, Video: "none"}.TS(t)
	s.Handle("/radio", &streams.Relay{Data: data, Chunk: len(data) / 50, Interval: 50 * time.Millisecond})
	dir, res, _ := captureLive(t, s, "/radio", 5*time.Second)
	runs, err := LoadRuns(dir)
	if err != nil || len(runs) != 1 {
		t.Fatalf("%d runs, %v, result %+v", len(runs), err, res)
	}
	if d := runs[0].Duration(); d < 9*time.Second {
		t.Errorf("%v recorded", d)
	}
	if n := decodeErrors(t, runs[0]); n > 0 {
		t.Errorf("%d decoding errors", n)
	}
}
