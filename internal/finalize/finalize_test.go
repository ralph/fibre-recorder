package finalize

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ralph/fibre-recorder/internal/clock"
	"github.com/ralph/fibre-recorder/internal/ffmpeg"
	"github.com/ralph/fibre-recorder/internal/fsutil"
	"github.com/ralph/fibre-recorder/internal/hls"
	"github.com/ralph/fibre-recorder/internal/recorder"
	"github.com/ralph/fibre-recorder/internal/source"
	"github.com/ralph/fibre-recorder/internal/testutil/streams"
)

// pieces is a source that has some media at once, each for a run of its own,
// and then stops the recording.
type pieces struct {
	media [][]byte
	stop  func()
}

func (p *pieces) Next(ctx context.Context) (source.Chunk, error) {
	if len(p.media) == 0 {
		p.stop()
		<-ctx.Done()
		return source.Chunk{}, ctx.Err()
	}
	c := source.Chunk{Data: p.media[0], Boundary: p.media[0] != nil}
	p.media = p.media[1:]
	return c, nil
}
func (p *pieces) Close() error { return nil }

func tools(t *testing.T) *ffmpeg.Tools {
	t.Helper()
	streams.NeedFFmpeg(t)
	tools, err := ffmpeg.Find(clock.Real{})
	if err != nil {
		t.Fatal(err)
	}
	return tools
}

// record captures media to a new folder, with a run for each piece.
func record(t *testing.T, media ...streams.Media) (dir string) {
	t.Helper()
	var ts [][]byte
	for _, m := range media {
		ts = append(ts, m.TS(t))
	}
	return recordTS(t, ts...)
}

// recordTS captures each piece of a stream to a run of its own.
func recordTS(t *testing.T, media ...[]byte) (dir string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "Kanal 1 - 'Was? 100%' - 2026-12-13 20.15 [1a2b3c4d]")
	ready := make(chan struct{})
	var c *recorder.Capture
	src := &pieces{media: slices.Clone(media), stop: func() { <-ready; c.Stop() }}
	src.media = append(src.media, nil) // once that's taken, the others were recorded
	r := &recorder.Recorder{Runner: tools(t), Clock: clock.Real{}, Log: slog.New(slog.NewTextHandler(t.Output(), nil)), Free: fsutil.Free}
	c = r.Start(t.Context(), recorder.Job{Dir: dir, Start: time.Now(), End: time.Now().Add(time.Minute), Source: src})
	close(ready)
	<-c.Done()
	if runs, err := recorder.LoadRuns(dir); err != nil || len(runs) != len(media) {
		t.Fatalf("%d runs, %v, %+v", len(runs), err, c.Result())
	}
	return dir
}

func finalizer(t *testing.T, tools Tools) *Finalizer {
	return New(Options{Tools: tools, Clock: clock.Real{}, Log: slog.New(slog.NewTextHandler(t.Output(), nil)), Free: fsutil.Free, Reserve: func() int64 { return 0 }})
}

func job(dir string) Job {
	return Job{Dir: dir, Info: Info{ID: "id", Title: "Was?", Channel: "Kanal 1", Outcome: recorder.Completed}}
}

// finalize does it all.
func finalize(t *testing.T, f *Finalizer, dir string) Info {
	t.Helper()
	info, err := f.Run(t.Context(), job(dir))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Thumbnail(t.Context(), dir); err != nil {
		t.Error(err)
	}
	return info
}

func files(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
		if fi, err := e.Info(); err != nil || !e.IsDir() && fi.Mode().Perm() != 0o644 {
			t.Errorf("%s: %v, %v", e.Name(), fi.Mode(), err)
		}
	}
	return strings.Join(names, " ")
}

// play decodes what a player gets from the index, piece by piece, and
// returns the pictures and the tracks of each part.
func play(t *testing.T, dir string) (frames []int, tracks []string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, IndexFile))
	if err != nil {
		t.Fatal(err)
	}
	list, err := hls.Parse(bytes.NewReader(b), &url.URL{Path: "/"})
	if err != nil || list.Media == nil || !list.Media.Ended {
		t.Fatalf("%v in\n%s", err, b)
	}
	parts := map[string][]byte{}
	for i, s := range list.Media.Segments {
		name := filepath.Base(s.URI)
		if parts[name] == nil {
			if parts[name], err = os.ReadFile(filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		}
		cut := func(r hls.Range) []byte { return parts[name][r.Offset : r.Offset+r.Length] }
		media := slices.Concat(cut(s.Map.Range), cut(s.Range))
		if i == 0 || s.Discontinuity {
			frames, tracks = append(frames, 0), append(tracks, streams.Tracks(t, media))
		}
		n := streams.Frames(t, media)
		if want := s.Duration.Seconds() * 25; float64(n) < want-1 || float64(n) > want+1 {
			t.Errorf("segment %d has %d frames and claims %v", i, n, s.Duration)
		}
		if s.Duration > list.Media.Target {
			t.Errorf("segment %d is longer than the target", i)
		}
		frames[len(frames)-1] += n
	}
	return frames, tracks
}

func TestOnePart(t *testing.T) {
	t.Parallel()
	tools := tools(t)
	dir := record(t, streams.Media{Length: 14 * time.Second, Audio: "eac3"}, streams.Media{Length: 8 * time.Second, Audio: "eac3"})
	info := finalize(t, finalizer(t, tools), dir)
	if got := files(t, dir); got != "index.m3u8 recording.json recording.mp4 runs thumbnail.jpg" {
		t.Errorf("files: %s", got)
	}
	if frames, tracks := play(t, dir); fmt.Sprint(frames, tracks) != "[550] [h264 320 eac3 2]" {
		t.Errorf("played %v %v", frames, tracks)
	}
	if d := info.Duration(); len(info.Parts) != 1 || (d-22*time.Second).Abs() > 100*time.Millisecond || info.Bytes() < 100_000 {
		t.Errorf("%v, %+v", d, info)
	}
	// The whole file is an ordinary video.
	b, _ := os.ReadFile(filepath.Join(dir, "recording.mp4"))
	if n := streams.Frames(t, b); n != 550 {
		t.Errorf("%d frames in the file", n)
	}
	var saved Info
	b, err := os.ReadFile(filepath.Join(dir, InfoFile))
	if err != nil || json.Unmarshal(b, &saved) != nil || saved.Title != "Was?" || saved.Version != 1 || saved.Parts[0].Bytes != info.Bytes() {
		t.Errorf("%v: %s", err, b)
	}

	if err := RemoveRuns(dir); err != nil {
		t.Fatal(err)
	}
	if got := files(t, dir); got != "index.m3u8 recording.json recording.mp4 thumbnail.jpg" {
		t.Errorf("files: %s", got)
	}
	// Asked again, it knows that it's done.
	again, err := finalizer(t, nil).Run(t.Context(), job(dir))
	if err != nil || again.Bytes() != info.Bytes() || again.Duration() != info.Duration() {
		t.Errorf("%+v, %v", again, err)
	}
}

func TestSeveralParts(t *testing.T) {
	t.Parallel()
	tools := tools(t)
	small, large := streams.Media{Length: 8 * time.Second}, streams.Media{Length: 8 * time.Second, Size: "640x360", Audio: "mp2"}
	dir := record(t, small, small, large, small)
	info := finalize(t, finalizer(t, tools), dir)
	if got := files(t, dir); got != "index.m3u8 part1.mp4 part2.mp4 part3.mp4 recording.json runs thumbnail.jpg" {
		t.Errorf("files: %s", got)
	}
	if frames, tracks := play(t, dir); fmt.Sprint(frames, tracks) != "[400 200 200] [h264 320 aac 2 h264 640 aac 2 h264 320 aac 2]" {
		t.Errorf("played %v %v", frames, tracks)
	}
	if p := info.Parts[1]; p.File != "part2.mp4" || !p.Tracks[1].Converted || !p.StartedAt.After(info.Parts[0].StartedAt) {
		t.Errorf("%+v", p)
	}
}

func TestRadio(t *testing.T) {
	t.Parallel()
	tools := tools(t)
	dir := record(t, streams.Media{Length: 20 * time.Second, Video: "none"})
	finalize(t, finalizer(t, tools), dir)
	if got := files(t, dir); got != "index.m3u8 recording.json recording.mp4 runs" {
		t.Errorf("files: %s", got)
	}
	b, _ := os.ReadFile(filepath.Join(dir, IndexFile))
	if n := strings.Count(string(b), "#EXTINF:"); n != 4 {
		t.Errorf("%d segments in\n%s", n, b)
	}
}

// fakeTools does what the real ones did for a recording before.
type fakeTools struct {
	from string // a finished recording

	mu            sync.Mutex
	joins         []time.Time
	joinErrs      []error // for the first calls
	thumbErr      error
	slow          time.Duration
	busy          bool
	spoil         func(b []byte) []byte
	measured      func() // after a run is measured
	laidOut       func() // after the joined file is read
	*ffmpeg.Tools        // Measure and Layout are ffprobe's
}

func (f *fakeTools) Join(ctx context.Context, dir string, _ []ffmpeg.Run, _ bool, out string) error {
	f.mu.Lock()
	if f.busy {
		f.mu.Unlock()
		return errors.New("two at a time")
	}
	f.busy = true
	f.joins = append(f.joins, time.Now())
	var fail error
	if len(f.joinErrs) > 0 {
		fail, f.joinErrs = f.joinErrs[0], f.joinErrs[1:]
	}
	f.mu.Unlock()
	defer func() { f.mu.Lock(); f.busy = false; f.mu.Unlock() }()
	b, err := os.ReadFile(filepath.Join(f.from, out))
	if err != nil {
		return err
	}
	if f.spoil != nil {
		b = f.spoil(b)
	}
	if err := os.WriteFile(filepath.Join(dir, out), b, 0o600); err != nil {
		return err
	}
	select {
	case <-time.After(f.slow):
	case <-ctx.Done():
		return ctx.Err()
	}
	return fail
}

func (f *fakeTools) Measure(ctx context.Context, init []byte, segments []ffmpeg.File) (ffmpeg.Media, error) {
	m, err := f.Tools.Measure(ctx, init, segments)
	if f.measured != nil {
		f.measured()
	}
	return m, err
}

func (f *fakeTools) Layout(ctx context.Context, path string) (ffmpeg.Layout, error) {
	l, err := f.Tools.Layout(ctx, path)
	if f.laidOut != nil {
		f.laidOut()
	}
	return l, err
}

func (f *fakeTools) Thumbnail(_ context.Context, _ string, _ time.Duration, out string) error {
	if f.thumbErr != nil {
		return f.thumbErr
	}
	return os.WriteFile(out, []byte("jpg"), 0o600)
}

// bench has a recording to finalize with fake tools, on fake time.
func bench(t *testing.T, test func(t *testing.T, dir string, f *Finalizer, tools *fakeTools)) {
	t.Helper()
	captured := record(t, streams.Media{Length: 13 * time.Second})
	done := t.TempDir()
	if err := os.CopyFS(done, os.DirFS(captured)); err != nil {
		t.Fatal(err)
	}
	real := tools(t)
	finalize(t, finalizer(t, real), done)
	synctest.Test(t, func(t *testing.T) {
		tools := &fakeTools{from: done, Tools: real}
		test(t, captured, finalizer(t, tools), tools)
	})
}

func TestRetries(t *testing.T) {
	t.Parallel()
	bench(t, func(t *testing.T, dir string, f *Finalizer, tools *fakeTools) {
		for i := range 10 {
			tools.joinErrs = append(tools.joinErrs, fmt.Errorf("broken at %d", i))
		}
		j := job(dir)
		var told []string
		j.Pending = func(err error) { told = append(told, err.Error()) }
		start := time.Now()
		if _, err := f.Run(t.Context(), j); err != nil {
			t.Fatal(err)
		}
		var at []int
		for _, j := range tools.joins {
			at = append(at, int(j.Sub(start)/time.Minute))
		}
		if want := []int{0, 10, 30, 70, 150, 310, 630, 1270, 2550, 3990, 5430}; !slices.Equal(at, want) {
			t.Errorf("tried after %v minutes", at)
		}
		if got := strings.Join(told, ", "); got != "recording.mp4: broken at 0" {
			t.Errorf("told: %s", got)
		}
		if got := files(t, dir); got != "index.m3u8 recording.json recording.mp4 runs" {
			t.Errorf("files: %s", got)
		}
	})
}

func TestNoSpace(t *testing.T) {
	t.Parallel()
	bench(t, func(t *testing.T, dir string, f *Finalizer, tools *fakeTools) {
		runs, _ := recorder.LoadRuns(dir)
		f.Reserve = func() int64 { return 1000 }
		start, checks := time.Now(), 0
		f.Free = func(path string) (int64, error) {
			free := runs[0].Bytes() + 1000
			if checks++; slices.Contains([]int{1, 2, 5, 6}, checks) {
				free -= int64(checks)
			}
			return free, nil
		}
		// After 0 and 10 min there's no space, after 20 and 30 it fails, after
		// 50 and 60 there's no space again.
		tools.joinErrs = []error{errors.New("broken"), errors.New("broken")}
		var told []bool
		j := job(dir)
		j.Pending = func(err error) {
			told = append(told, errors.Is(err, ErrNoSpace))
			if got := files(t, dir); got != "runs" {
				t.Errorf("files: %s", got)
			}
		}
		if _, err := f.Run(t.Context(), j); err != nil || !slices.Equal(told, []bool{true, false, true}) || time.Since(start) != 70*time.Minute {
			t.Errorf("%v, told %v, took %v", err, told, time.Since(start))
		}
	})
}

// A file that lacks something isn't accepted.
func TestChecksTheFile(t *testing.T) {
	t.Parallel()
	bench(t, func(t *testing.T, dir string, f *Finalizer, tools *fakeTools) {
		var told error
		ctx, cancel := context.WithCancel(t.Context())
		j := job(dir)
		j.Pending = func(err error) { told = err; cancel() }
		tools.spoil = func(b []byte) []byte { // without the last fragment
			return b[:bytes.LastIndex(b, []byte("moof"))-4]
		}
		if _, err := f.Run(ctx, j); !errors.Is(err, context.Canceled) || told == nil || !strings.Contains(told.Error(), "missing") {
			t.Errorf("%v, told %v", err, told)
		}
		if got := files(t, dir); got != "runs" {
			t.Errorf("files: %s", got)
		}
	})
}

// The last sample lacks a byte, the rest is in place: ffprobe doesn't mind.
func TestChecksTheLastSample(t *testing.T) {
	t.Parallel()
	bench(t, func(t *testing.T, dir string, f *Finalizer, tools *fakeTools) {
		var told error
		ctx, cancel := context.WithCancel(t.Context())
		j := job(dir)
		j.Pending = func(err error) { told = err; cancel() }
		tools.spoil = func(b []byte) []byte {
			at := bytes.LastIndex(b, []byte("mfra")) - 4
			return slices.Delete(b, at-1, at)
		}
		if _, err := f.Run(ctx, j); !errors.Is(err, context.Canceled) || told == nil || !strings.Contains(told.Error(), "past the end") {
			t.Errorf("%v, told %v", err, told)
		}
	})
}

// A segment's media can't be read, though it has its size.
func TestChecksEachSegment(t *testing.T) {
	t.Parallel()
	bench(t, func(t *testing.T, dir string, f *Finalizer, tools *fakeTools) {
		runs, err := recorder.LoadRuns(dir)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(runs[0].Dir, runs[0].Segments[1].Name)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		copy(b[bytes.Index(b, []byte("moof")):], "free")
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		var told error
		ctx, cancel := context.WithCancel(t.Context())
		j := job(dir)
		j.Pending = func(err error) { told = err; cancel() }
		if _, err := f.Run(ctx, j); !errors.Is(err, context.Canceled) || told == nil || !strings.Contains(told.Error(), "part 2 has no media") {
			t.Errorf("%v, told %v", err, told)
		}
	})
}

// All samples are there, but their times aren't what was recorded.
func TestChecksTheLength(t *testing.T) {
	t.Parallel()
	bench(t, func(t *testing.T, dir string, f *Finalizer, tools *fakeTools) {
		tools.spoil = func(b []byte) []byte { // the last sound comes 10 s later
			at := bytes.LastIndex(b, []byte("tfdt")) + 8
			binary.BigEndian.PutUint64(b[at:], binary.BigEndian.Uint64(b[at:])+10*48_000)
			return b
		}
		ctx, cancel := context.WithCancel(t.Context())
		var told error
		j := job(dir)
		j.Pending = func(err error) { told = err; cancel() }
		if _, err := f.Run(ctx, j); !errors.Is(err, context.Canceled) || told == nil || !strings.Contains(told.Error(), "long instead of 13.") {
			t.Errorf("%v, told %v", err, told)
		}
	})
}

// Two calls at once: the second one mustn't start over.
func TestTwiceAtOnce(t *testing.T) {
	t.Parallel()
	bench(t, func(t *testing.T, dir string, f *Finalizer, tools *fakeTools) {
		tools.slow = time.Minute
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				if info, err := f.Run(t.Context(), job(dir)); err != nil || len(info.Parts) != 1 {
					t.Errorf("%+v, %v", info, err)
				}
			})
		}
		wg.Wait()
		if len(tools.joins) != 1 {
			t.Errorf("%d joins", len(tools.joins))
		}
	})
}

// A disk that comes back is enough to go on.
func TestUnreadableInfo(t *testing.T) {
	t.Parallel()
	bench(t, func(t *testing.T, dir string, f *Finalizer, tools *fakeTools) {
		want := finalize(t, f, dir)
		info, away := filepath.Join(dir, InfoFile), filepath.Join(dir, "away")
		if err := os.Rename(info, away); err != nil {
			t.Fatal(err)
		}
		j := job(dir)
		j.Pending = func(error) {
			if got := files(t, dir); got != "away index.m3u8 recording.mp4 runs thumbnail.jpg" {
				t.Errorf("files: %s", got)
			}
			if err := os.Rename(away, info); err != nil {
				t.Error(err)
			}
		}
		if got, err := f.Run(t.Context(), j); err != nil || got.Bytes() != want.Bytes() || len(tools.joins) != 1 {
			t.Errorf("%+v, %v, %d joins", got, err, len(tools.joins))
		}
	})
}

// The runs stay if something is wrong with the files.
func TestRemoveRunsChecks(t *testing.T) {
	t.Parallel()
	bench(t, func(t *testing.T, dir string, f *Finalizer, tools *fakeTools) {
		info := finalize(t, f, dir)
		if err := os.Truncate(filepath.Join(dir, "recording.mp4"), info.Bytes()-1); err != nil {
			t.Fatal(err)
		}
		if err := RemoveRuns(dir); err == nil {
			t.Error("removed the runs")
		}
		if runs, err := recorder.LoadRuns(dir); err != nil || len(runs) != 1 {
			t.Errorf("%d runs, %v", len(runs), err)
		}
	})
}

// Nothing is moved into place any more once we shut down.
func TestStopsBeforeMoving(t *testing.T) {
	t.Parallel()
	bench(t, func(t *testing.T, dir string, f *Finalizer, tools *fakeTools) {
		ctx, cancel := context.WithCancel(t.Context())
		tools.laidOut = cancel
		if _, err := f.Run(ctx, job(dir)); !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		if got := files(t, dir); got != "runs" {
			t.Errorf("files: %s", got)
		}
	})
}

// After a crash at any point, the next try gets it done.
func TestRecovers(t *testing.T) {
	t.Parallel()
	bench(t, func(t *testing.T, dir string, f *Finalizer, tools *fakeTools) {
		leave := func(names ...string) {
			for _, n := range names {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, n)), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, n), []byte("old"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
		const all = "index.m3u8 recording.json recording.mp4 runs thumbnail.jpg"
		check := func(when string, joins int) {
			t.Helper()
			info := finalize(t, f, dir)
			if info.Bytes() < 1000 || len(tools.joins) != joins {
				t.Errorf("%s: %+v, %d joins", when, info, len(tools.joins))
			}
			if got := files(t, dir); got != all {
				t.Errorf("%s: files: %s", when, got)
			}
			if b, _ := os.ReadFile(filepath.Join(dir, "recording.mp4")); int64(len(b)) != info.Bytes() {
				t.Errorf("%s: %d bytes", when, len(b))
			}
		}
		leave(".finalize/recording.mp4", ".finalize/run1.m3u8")
		check("while joining", 1)
		os.Remove(filepath.Join(dir, IndexFile))
		leave("part1.mp4", "part2.mp4", "part1.de.vtt", "subtitles.de.m3u8", MasterFile, ".recording.json.123.tmp")
		check("before the index", 2)
		os.Remove(filepath.Join(dir, ThumbnailFile))
		leave(".thumbnail.jpg")
		check("before the thumbnail", 2)
	})
}

func TestThumbnail(t *testing.T) {
	t.Parallel()
	bench(t, func(t *testing.T, dir string, f *Finalizer, tools *fakeTools) {
		if err := f.Thumbnail(t.Context(), dir); err == nil {
			t.Error("a thumbnail of a recording that isn't finalized")
		}
		if _, err := f.Run(t.Context(), job(dir)); err != nil {
			t.Error(err)
		}
		tools.thumbErr = errors.New("broken")
		if err := f.Thumbnail(t.Context(), dir); !errors.Is(err, tools.thumbErr) {
			t.Error(err)
		}
		if got := files(t, dir); got != "index.m3u8 recording.json recording.mp4 runs" {
			t.Errorf("files: %s", got)
		}
	})
}

// The picture comes from the parts that have one.
func TestThumbnailWithoutVideoLater(t *testing.T) {
	t.Parallel()
	tools := tools(t)
	dir := record(t, streams.Media{Length: 4 * time.Second}, streams.Media{Length: 60 * time.Second, Video: "none"})
	finalize(t, finalizer(t, tools), dir)
	if got := files(t, dir); got != "index.m3u8 part1.mp4 part2.mp4 recording.json runs thumbnail.jpg" {
		t.Errorf("files: %s", got)
	}
}

// What's on the disk isn't what the manifest says.
func TestDamagedRun(t *testing.T) {
	t.Parallel()
	bench(t, func(t *testing.T, dir string, f *Finalizer, tools *fakeTools) {
		runs, err := recorder.LoadRuns(dir)
		if err != nil {
			t.Fatal(err)
		}
		last := runs[0].Segments[len(runs[0].Segments)-1]
		if err := os.Truncate(filepath.Join(runs[0].Dir, last.Name), last.Bytes-1); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		var told error
		j := job(dir)
		j.Pending = func(err error) { told = err; cancel() }
		if _, err := f.Run(ctx, j); !errors.Is(err, context.Canceled) || told == nil || !strings.Contains(told.Error(), "run 1: "+last.Name+" has") || len(tools.joins) > 0 {
			t.Errorf("%v, told %v, %d joins", err, told, len(tools.joins))
		}
	})
}

// One packet lost at the start of a run damages its first pictures, as
// ordinary reception does. They are still worth a file.
func TestLostPacket(t *testing.T) {
	t.Parallel()
	for name, m := range map[string]streams.Media{
		"H.264": {Length: 8 * time.Second, BFrames: true},
		"HEVC":  {Length: 8 * time.Second, Video: "libx265"},
		"MPEG2": {Length: 8 * time.Second, Video: "mpeg2video", Audio: "mp2"},
	} {
		whole := m.TS(t)
		for _, at := range []int{5, 10, 12, 15, 20, 30} {
			t.Run(fmt.Sprint(name, " ", at), func(t *testing.T) {
				t.Parallel()
				dir := recordTS(t, slices.Concat(whole[:at*188], whole[(at+1)*188:]))
				if _, err := finalizer(t, tools(t)).try(t.Context(), job(dir)); err != nil {
					t.Error(err)
				}
			})
		}
	}
}

func TestOneAtATime(t *testing.T) {
	t.Parallel()
	bench(t, func(t *testing.T, dir string, f *Finalizer, tools *fakeTools) {
		tools.slow = time.Minute
		other := filepath.Join(filepath.Dir(dir), "other")
		if err := os.CopyFS(other, os.DirFS(dir)); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		var wg sync.WaitGroup
		for _, d := range []string{dir, other} {
			wg.Go(func() {
				if _, err := f.Run(t.Context(), job(d)); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if took := time.Since(start); took != 2*time.Minute {
			t.Errorf("took %v", took)
		}
		// What's finalized doesn't wait for the others.
		f.turn <- struct{}{}
		if _, err := f.Run(t.Context(), job(dir)); err != nil {
			t.Error(err)
		}
	})
}

// When we shut down, nobody waits until a whole recording is checked.
func TestStopsWhileChecking(t *testing.T) {
	t.Parallel()
	bench(t, func(t *testing.T, dir string, f *Finalizer, tools *fakeTools) {
		ctx, cancel := context.WithCancel(t.Context())
		tools.measured = cancel
		if _, err := f.Run(ctx, job(dir)); !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		if got := files(t, dir); got != "runs" {
			t.Errorf("files: %s", got)
		}
	})
}

func TestNothingToFinalize(t *testing.T) {
	dir := t.TempDir()
	if err := RemoveRuns(dir); err == nil {
		t.Error("removed the runs of a recording that isn't finalized")
	}
	if _, err := finalizer(t, nil).Run(t.Context(), job(dir)); !errors.Is(err, ErrNoMedia) {
		t.Error(err)
	}
	// If the folder is gone, the disk may be: that's not for good.
	ctx, cancel := context.WithCancel(t.Context())
	j := job(filepath.Join(dir, "none"))
	j.Pending = func(error) { cancel() }
	if _, err := finalizer(t, nil).Run(ctx, j); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
}

func TestFolder(t *testing.T) {
	at := time.Date(2026, 12, 13, 20, 15, 0, 0, time.FixedZone("", 3600))
	const id = "0193c1a2-7b3c-7def-8123-456789abcdef"
	for _, c := range []struct{ channel, title, want string }{
		{"Kanal 1", "Krimi", "Kanal 1 - Krimi"},
		{"A/V: \"x\" <y>|*?\\", "..Was?\n\u202eNun ", "A-V- -x- -y----- - Was- Nun"},
		{"", " . ", ""},
		{strings.Repeat("ä", 50), strings.Repeat("日本", 50), strings.Repeat("ä", 20) + " - " + strings.Repeat("日本", 11)},
		{"Bad \xff bytes", "T", "Bad bytes - T"},
		{"NUL.tv", "T", "_NUL.tv - T"},
		{"", "aux.", "aux"},
	} {
		want := c.want
		if want != "" {
			want += " - "
		}
		want = "2026/" + want + "2026-12-13 20.15 [89abcdef]"
		got := Folder(c.channel, c.title, at, id)
		if got != filepath.FromSlash(want) {
			t.Errorf("%q, want %q", got, want)
		}
		if n := len(filepath.Base(got)); n > 143 {
			t.Errorf("%d bytes", n)
		}
	}
}

// What is served is what's written.
func TestIsMedia(t *testing.T) {
	for _, name := range []string{partName(0, 1), partName(0, 2), partName(11, 12), MasterFile} {
		if !IsMedia(name) {
			t.Errorf("%s isn't served", name)
		}
	}
	for _, name := range []string{"", "part.mp4", "part1.mp4/", "recording.json", "xrecording.mp4", "recording.vtt", "x.de.vtt", "recording.de.vtt/x", "recording.../x.vtt", "subtitles.m3u8", ThumbnailFile, IndexFile} {
		if IsMedia(name) {
			t.Errorf("%q is served", name)
		}
	}
}
