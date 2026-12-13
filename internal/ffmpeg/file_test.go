package ffmpeg

import (
	"bytes"
	"context"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fibre-recorder/internal/mp4"
	"fibre-recorder/internal/testutil/streams"
)

// recordTo records media to a new run in dir and returns its files
// as a folder next to it sees them.
func recordTo(t *testing.T, tools *Tools, dir, name string, m streams.Media) (out Run, tracks []Track) {
	t.Helper()
	run := filepath.Join(dir, name)
	if err := os.Mkdir(run, 0o755); err != nil {
		t.Fatal(err)
	}
	ts := m.TS(t)
	found, err := tools.Probe(TS, ts)
	if err != nil {
		t.Fatal(err)
	}
	if tracks, _, err = Tracks([][]Stream{found}, nil); err != nil {
		t.Fatal(err)
	}
	p, err := tools.Start(run, []Format{TS}, tracks)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Write(0, ts); err != nil {
		t.Fatal(err)
	}
	p.Finish()
	<-p.Done()
	segments, err := p.Segments()
	if err != nil || p.Err() != nil {
		t.Fatal(err, p.Err())
	}
	out.Init = "../" + name + "/" + InitFile
	for _, s := range segments {
		out.Segments = append(out.Segments, Segment{"../" + name + "/" + s.Name, s.Duration})
	}
	return out, tracks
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
			dir := filepath.Join(t.TempDir(), "Das Erste - 'Wer weiß?' 100%d")
			if err := os.MkdirAll(filepath.Join(dir, "work"), 0o755); err != nil {
				t.Fatal(err)
			}
			m.Length = 13 * time.Second
			a, tracks := recordTo(t, tools, dir, "001", m)
			m.Length = 7 * time.Second
			b, _ := recordTo(t, tools, dir, "002", m)
			out := filepath.Join(dir, "work", "out.mp4")
			video := tracks[0].Type == "video"
			if err := tools.Join(t.Context(), filepath.Join(dir, "work"), []Run{a, b}, video, "out.mp4"); err != nil {
				t.Fatal(err)
			}
			got, err := tools.ProbeFile(t.Context(), out)
			if err != nil || len(got) != len(tracks) {
				t.Fatalf("%d tracks, %v", len(got), err)
			}
			// Each fragment can be
			// decoded after the init section.
			data, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			l, err := mp4.Read(bytes.NewReader(data), int64(len(data)))
			if err != nil {
				t.Fatal(err)
			}
			samples := int64(0)
			for _, r := range []Run{a, b} {
				for _, s := range r.Segments {
					b, err := os.ReadFile(filepath.Join(dir, "work", s.Name))
					if err != nil {
						t.Fatal(err)
					}
					n, err := mp4.Samples(bytes.NewReader(b), int64(len(b)))
					if err != nil {
						t.Fatal(err)
					}
					samples += n
				}
			}
			if l.Samples != samples {
				t.Errorf("%d samples from %d", l.Samples, samples)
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

func TestJoinFails(t *testing.T) {
	tools := tools(t)
	dir := t.TempDir()
	if err := tools.Join(t.Context(), dir, []Run{{"none/init.mp4", []Segment{{"none/seg.m4s", time.Second}}}}, true, "out.mp4"); err == nil || !strings.HasPrefix(err.Error(), "ffmpeg: exit status") {
		t.Errorf("missing files: %v", err)
	}
	if err := tools.Join(t.Context(), dir, []Run{{"init.mp4", []Segment{{"50%.m4s", time.Second}}}}, true, "out.mp4"); err == nil {
		t.Error("a name that needs escaping was accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := tools.ProbeFile(ctx, "x"); err == nil || !strings.Contains(err.Error(), "canceled") {
		t.Errorf("cancelled: %v", err)
	}
}
