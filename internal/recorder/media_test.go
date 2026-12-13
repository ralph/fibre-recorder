package recorder

import (
	"context"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/ffmpeg"
	"fibre-recorder/internal/fsutil"
	"fibre-recorder/internal/source"
	"fibre-recorder/internal/testutil/streams"
)

// captureLive records a path of s for a while, with the real ffmpeg, source
// and clock.
func captureLive(t *testing.T, s *streams.Server, path string, window time.Duration) (dir string, res Result, events []EventKind) {
	t.Helper()
	tools, err := ffmpeg.Find(clock.Real{})
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal(err)
		}
		t.Skip(err)
	}
	dir = t.TempDir()
	r := &Recorder{Runner: tools, Clock: clock.Real{}, Log: slog.New(slog.NewTextHandler(t.Output(), nil)), Free: fsutil.Free, Tolerance: 10 * time.Second}
	now := time.Now()
	c := r.Start(t.Context(), Job{
		Dir: dir, Start: now, End: now.Add(window),
		Source: source.New(source.Options{Fetch: s.Client(), Clock: clock.Real{}, Resolve: func(context.Context) (source.Target, error) {
			return source.Target{URL: s.URL(path), Header: http.Header{}}, nil
		}}),
		Event: func(e Event) { events = append(events, e.Kind) },
	})
	<-c.Done()
	return dir, c.Result(), events
}

// probeRun decodes a run and returns its video frames, and codec and size or
// channels per track.
func probeRun(t *testing.T, dir string, r Run) (frames int, tracks string) {
	t.Helper()
	media, err := os.ReadFile(filepath.Join(runDir(dir, r.Number), ffmpeg.InitFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range r.Segments {
		b, err := os.ReadFile(filepath.Join(runDir(dir, r.Number), s.Name))
		if err != nil {
			t.Fatal(err)
		}
		media = append(media, b...)
	}
	n := streams.FFprobe(t, media, "-count_frames", "-select_streams", "v:0", "-show_entries", "stream=nb_read_frames", "-of", "default=nw=1:nk=1")
	frames, _ = strconv.Atoi(strings.TrimSpace(n))
	tracks = streams.FFprobe(t, media, "-show_entries", "stream=codec_name,width,channels", "-of", "default=nw=1:nk=1")
	return frames, strings.Join(strings.Fields(tracks), " ")
}

func TestLiveTS(t *testing.T) {
	t.Parallel()
	a := streams.Media{Length: 10 * time.Second}.TS(t)
	b := streams.Media{Length: 10 * time.Second, Size: "640x360", Audio: "mp2"}.TS(t)
	s := streams.NewServer(t)
	// Ten times as fast as live, and cut in the middle of the first half.
	s.Handle("/ch1", &streams.Relay{Data: slices.Concat(a, b), Chunk: len(a) / 50, Interval: 20 * time.Millisecond, DropAfter: len(a) / 2, Join: 1000})
	dir, res, events := captureLive(t, s, "/ch1", 6*time.Second)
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
		frames, tracks := probeRun(t, dir, runs[i])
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

func TestLiveHLSWithSeparateAudio(t *testing.T) {
	t.Parallel()
	for name, fmp4 := range map[string]bool{"TS": false, "fMP4": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			v := &streams.Playlist{Segments: streams.Media{Length: 20 * time.Second, Audio: "none", FMP4: fmp4}.HLS(t), First: 4000, PerLoad: 1, Endless: true}
			a := &streams.Playlist{Segments: streams.Media{Length: 20 * time.Second, Video: "none", FMP4: fmp4, Segment: 3 * time.Second}.HLS(t), First: 12, PerLoad: 1, Endless: true}
			v.Publish(7)
			a.Publish(4)
			s := streams.NewServer(t)
			s.AddHLS("video", v)
			s.AddHLS("audio", a)
			s.Handle("/ch1.m3u8", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Write([]byte("#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"one\",DEFAULT=YES,URI=\"/audio.m3u8\"\n" +
					"#EXT-X-STREAM-INF:BANDWIDTH=1000000,RESOLUTION=320x180,AUDIO=\"a\"\n/video.m3u8\n"))
			}))
			dir, res, _ := captureLive(t, s, "/ch1.m3u8", 6*time.Second)
			if res.Outcome != Completed || res.Duration < 6*time.Second {
				t.Errorf("result %+v", res)
			}
			runs, err := LoadRuns(dir)
			if err != nil || len(runs) != 1 {
				t.Fatalf("%d runs, %v", len(runs), err)
			}
			frames, tracks := probeRun(t, dir, runs[0])
			if want := runs[0].Duration().Seconds() * 25; math.Abs(float64(frames)-want) > 2 || tracks != "h264 320 aac 2" {
				t.Errorf("%d frames, want %v; %s", frames, want, tracks)
			}
		})
	}
}
