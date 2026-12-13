package ffmpeg

import (
	"bytes"
	"context"
	"image/jpeg"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"fibre-recorder/internal/mp4"
	"fibre-recorder/internal/testutil/streams"
)

// measured describes a run in dir for a Join in a folder next to it, and
// counts its samples.
func measured(t *testing.T, dir, run string, segments []Segment) (Run, int64) {
	t.Helper()
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join(dir, run, name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	init := read(InitFile)
	var media mp4.Media
	for _, s := range segments {
		b := read(s.Name)
		m, err := mp4.Measure(init, bytes.NewReader(b), int64(len(b)))
		if err != nil {
			t.Fatal(err)
		}
		media.Add(m)
	}
	return Run{"../" + run, segments, media.End}, media.Samples
}

func TestJoin(t *testing.T) {
	tools := tools(t)
	for name, m := range map[string]streams.Media{
		"H.264, AAC":    {},
		"H.264, AC-3":   {Audio: "ac3"},
		"HEVC, E-AC-3":  {Video: "libx265", Audio: "eac3", Channels: 6},
		"MPEG-2, MP2":   {Video: "mpeg2video", Audio: "mp2"},
		"radio":         {Video: "none"},
		"without sound": {Audio: "none"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "Kanal 1 - 'Wer weiß?' 100%d")
			for _, d := range []string{"work", "001", "002"} {
				if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			m.Length = 13 * time.Second
			a, tracks := recordTo(t, tools, filepath.Join(dir, "001"), []Format{TS}, m.TS(t))
			m.Length = 7 * time.Second
			b, _ := recordTo(t, tools, filepath.Join(dir, "002"), []Format{TS}, m.TS(t))
			first, samples := measured(t, dir, "001", a)
			second, more := measured(t, dir, "002", b)
			runs := []Run{first, second}
			out := filepath.Join(dir, "work", "out.mp4")
			video := tracks[0].Type == "video"
			if err := tools.Join(t.Context(), filepath.Join(dir, "work"), runs, video, "out.mp4"); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			l, err := mp4.Read(bytes.NewReader(data), int64(len(data)))
			if err != nil {
				t.Fatal(err)
			}
			// The init section is enough to know the tracks, and to decode
			// any fragment.
			got := probe(t, tools, MP4, data[:l.Init])
			if !slices.EqualFunc(got, tracks, func(s Stream, t Track) bool {
				return s.Type == t.Type && s.Codec == t.Output().Codec && s.Language == t.Language
			}) {
				t.Errorf("tracks %+v", got)
			}
			if tags := streams.FFprobe(t, data, "-show_entries", "stream=codec_tag_string", "-of", "default=nw=1:nk=1"); m.Video == "libx265" && !strings.HasPrefix(tags, "hvc1") {
				t.Errorf("Apple's players don't play HEVC with the tags %q", tags)
			}
			if a := tracks[len(tracks)-1]; a.Type == "audio" && a.Language != "deu" {
				t.Errorf("recorded the language %q", a.Language)
			}
			if l.Samples != samples+more {
				t.Errorf("%d samples from %d and %d", l.Samples, samples, more)
			}
			sum := time.Duration(0)
			for i, f := range l.Fragments {
				sum += f.Duration
				if f.Duration <= 0 || f.Duration > 2500*time.Millisecond {
					t.Errorf("fragment %d: %+v", i, f)
				}
			}
			if len(l.Fragments) < 9 || len(l.Fragments) > 21 || (sum-20*time.Second).Abs() > 200*time.Millisecond {
				t.Errorf("%d fragments, %v", len(l.Fragments), sum)
			}
			if !video {
				return
			}
			if n := streams.Frames(t, data); n != 500 {
				t.Errorf("%d frames", n)
			}
			f := l.Fragments[len(l.Fragments)/2]
			piece := append(bytes.Clone(data[:l.Init]), data[f.Offset:f.Offset+f.Size]...)
			if n := streams.Frames(t, piece); n != 25 {
				t.Errorf("%d frames in a fragment", n)
			}
			thumb := filepath.Join(dir, "thumb 100%d.jpg")
			if err := tools.Thumbnail(t.Context(), out, 2*time.Second, thumb); err != nil {
				t.Fatal(err)
			}
			b2, _ := os.ReadFile(thumb)
			if img, err := jpeg.DecodeConfig(bytes.NewReader(b2)); err != nil || img.Width != 640 || img.Height != 360 {
				t.Errorf("thumbnail %+v, %v", img, err)
			}
		})
	}
}

// Audio usually starts before the picture. AVPlayer takes the times from the
// fragments and ignores edit lists, so these mustn't be needed, neither while
// recording nor in the joined file.
func TestAudioStartsFirst(t *testing.T) {
	tools := tools(t)
	const lead, length = 700 * time.Millisecond, 10 * time.Second
	dir := t.TempDir()
	for _, d := range []string{"work", "001"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	segments, _ := recordTo(t, tools, filepath.Join(dir, "001"), []Format{TS}, streams.Media{Length: length, Lead: lead, Audio: "ac3"}.TS(t))
	run, _ := measured(t, dir, "001", segments)
	if err := tools.Join(t.Context(), filepath.Join(dir, "work"), []Run{run, run, run}, true, "out.mp4"); err != nil {
		t.Fatal(err)
	}
	live, err := os.ReadFile(filepath.Join(dir, "001", InitFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range segments {
		b, err := os.ReadFile(filepath.Join(dir, "001", s.Name))
		if err != nil {
			t.Fatal(err)
		}
		live = append(live, b...)
	}
	joined, err := os.ReadFile(filepath.Join(dir, "work", "out.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		data []byte
		runs int
	}{"live": {live, 1}, "joined": {joined, 3}} {
		if bytes.Contains(c.data, []byte("elst")) {
			t.Errorf("%s: there are edit lists", name)
		}
		video, audio := packetTimes(t, c.data, "v"), packetTimes(t, c.data, "a")
		for run := range c.runs {
			start := time.Duration(run) * length
			// The first picture is there from the start, the second one when
			// it was sent: 0.7 s and one frame after the sound.
			n := len(video) / c.runs * run
			if got := video[n+1] - start; (got - lead - 40*time.Millisecond).Abs() > 100*time.Millisecond {
				t.Errorf("%s: the second picture of run %d comes after %v", name, run, got)
			}
			if got := audio[len(audio)/c.runs*run] - start; got.Abs() > 100*time.Millisecond {
				t.Errorf("%s: the sound of run %d comes after %v", name, run, got)
			}
		}
		for i := 1; i < len(audio); i++ {
			if d := audio[i] - audio[i-1]; d < 30*time.Millisecond || d > 100*time.Millisecond {
				t.Errorf("%s: %v between two audio frames", name, d)
			}
		}
	}
}

// packetTimes are the decoding times of a stream's packets.
func packetTimes(t *testing.T, media []byte, stream string) (out []time.Duration) {
	t.Helper()
	for _, f := range strings.Fields(streams.FFprobe(t, media, "-select_streams", stream, "-show_entries", "packet=dts_time", "-of", "default=nw=1:nk=1")) {
		s, err := strconv.ParseFloat(f, 64)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, time.Duration(s*float64(time.Second)))
	}
	if len(out) < 2 {
		t.Fatal("no packets")
	}
	return out
}

func TestJoinFails(t *testing.T) {
	tools := tools(t)
	dir := t.TempDir()
	if err := tools.Join(t.Context(), dir, []Run{{"none", []Segment{{"seg.m4s", time.Second}}, time.Second}}, true, "out.mp4"); err == nil || !strings.HasPrefix(err.Error(), "ffmpeg: exit status") {
		t.Errorf("missing files: %v", err)
	}
	if err := tools.Join(t.Context(), dir, []Run{{"..", []Segment{{"50%.m4s", time.Second}}, time.Second}}, true, "out.mp4"); err == nil {
		t.Error("a name that needs escaping was accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := tools.Thumbnail(ctx, "x", 0, "y"); err == nil || !strings.Contains(err.Error(), "canceled") {
		t.Errorf("cancelled: %v", err)
	}
}
