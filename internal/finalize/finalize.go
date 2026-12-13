// Package finalize turns the runs of a recording into ordinary video files:
// one MP4 per stretch in the same format, an HLS index over all of them, a
// thumbnail, and a description of the recording (spec §6.4). Until it has
// succeeded the runs stay, and can be played.
package finalize

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"time"

	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/ffmpeg"
	"fibre-recorder/internal/fsutil"
	"fibre-recorder/internal/mp4"
	"fibre-recorder/internal/recorder"
)

// Files of a finished recording.
const (
	// IndexFile is the playlist over the parts. A recording is finalized
	// once it's there.
	IndexFile     = "index.m3u8"
	ThumbnailFile = "thumbnail.jpg"
	InfoFile      = "recording.json"

	workDir  = ".finalize"
	fileMode = 0o644
)

const (
	// retryEvery is how long to wait for space. After another error the
	// wait doubles up to retryMax: each try writes a copy of everything.
	retryEvery = 10 * time.Minute
	retryMax   = 24 * time.Hour
)

var (
	// ErrNoMedia is a recording without anything to finalize.
	ErrNoMedia = errors.New("the recording has no media")
	// ErrNoSpace means that there's no room for the files next to the runs.
	ErrNoSpace = errors.New("there isn't enough free space to make the video file")
)

// Tools is ffmpeg: *ffmpeg.Tools.
type Tools interface {
	Join(ctx context.Context, dir string, runs []ffmpeg.Run, video bool, out string) error
	Probe(format ffmpeg.Format, parts ...[]byte) ([]ffmpeg.Stream, error)
	Thumbnail(ctx context.Context, video string, at time.Duration, out string) error
}

// Finalizer finalizes recordings, one at a time: it's the disk that limits
// the speed.
type Finalizer struct {
	Options
	turn  chan struct{}
	thumb sync.Mutex // one thumbnail at a time
}

// Options configures New. All are required.
type Options struct {
	Tools Tools
	Clock clock.Clock
	Log   *slog.Logger
	// Free is how much space is left where path is: fsutil.Free.
	Free func(path string) (int64, error)
	// Reserve is the free space that has to remain.
	Reserve func() int64
}

// New returns a Finalizer.
func New(o Options) *Finalizer { return &Finalizer{Options: o, turn: make(chan struct{}, 1)} }

// Job is a recording to finalize.
type Job struct {
	// Dir is the recording's folder. Its capture has ended: if it was cut
	// off, Recorder.Start has to repair the runs first. They are only read
	// here.
	Dir  string
	Info Info
	// Pending hears why the files can't be made yet: ErrNoSpace or another
	// error. It's called again only when it changes between the two. It
	// mustn't block. Optional.
	Pending func(error)
}

// Run finalizes a recording and returns once that's done. What can't be done
// yet is tried again until ctx ends; after a restart, call Run again. If the
// recording was finalized before, it says so right away.
func (f *Finalizer) Run(ctx context.Context, job Job) (Info, error) {
	if info, ok, _ := Load(job.Dir); ok {
		return info, nil
	}
	wait, told, toldNoSpace := retryEvery, false, false
	for {
		info, err := f.try(ctx, job)
		if err == nil {
			f.Log.Info("finalized", "dir", job.Dir, "parts", len(info.Parts), "duration", info.Duration(), "bytes", info.Bytes())
			return info, nil
		}
		if ctx.Err() != nil || errors.Is(err, ErrNoMedia) {
			return Info{}, err
		}
		noSpace := errors.Is(err, ErrNoSpace)
		if noSpace {
			wait = retryEvery
		}
		f.Log.Warn("a recording can't be finalized yet", "dir", job.Dir, "error", err, "retry_in", wait)
		if job.Pending != nil && (!told || noSpace != toldNoSpace) {
			job.Pending(err)
		}
		told, toldNoSpace = true, noSpace
		select {
		case <-ctx.Done():
			return Info{}, ctx.Err()
		case <-f.Clock.After(wait):
		}
		if !noSpace {
			wait = min(2*wait, retryMax)
		}
	}
}

// Load returns the description of a finalized recording. ok is false if it
// isn't finalized.
func Load(dir string) (info Info, ok bool, err error) {
	if _, err := os.Stat(filepath.Join(dir, IndexFile)); errors.Is(err, fs.ErrNotExist) {
		return Info{}, false, nil
	} else if err != nil {
		return Info{}, false, err
	}
	b, err := os.ReadFile(filepath.Join(dir, InfoFile))
	if err == nil {
		err = json.Unmarshal(b, &info)
	}
	if err != nil {
		return Info{}, false, fmt.Errorf("the recording is finalized, but: %w", err)
	}
	return info, true, nil
}

// try makes the files. The index is the last one: with it the recording is
// finalized.
func (f *Finalizer) try(ctx context.Context, job Job) (Info, error) {
	select {
	case f.turn <- struct{}{}:
		defer func() { <-f.turn }()
	case <-ctx.Done():
		return Info{}, ctx.Err()
	}
	if _, err := os.Stat(job.Dir); err != nil {
		return Info{}, err // a disk may be missing: not the same as no media
	}
	// Before anything is deleted: somebody else may have been faster.
	if info, ok, err := Load(job.Dir); ok || err != nil {
		return info, err
	}
	runs, err := recorder.LoadRuns(job.Dir)
	if err != nil {
		return Info{}, err
	}
	runs = slices.DeleteFunc(runs, func(r recorder.Run) bool { return len(r.Segments) == 0 })
	if len(runs) == 0 {
		return Info{}, ErrNoMedia
	}
	work := filepath.Join(job.Dir, workDir)
	if err := removeRest(job.Dir, work); err != nil {
		return Info{}, err
	}
	if err := f.space(job.Dir, runs); err != nil {
		return Info{}, err
	}
	if err := os.Mkdir(work, 0o755); err != nil {
		return Info{}, err
	}
	defer os.RemoveAll(work)

	groups := group(runs)
	info := job.Info
	info.Version, info.Parts = infoVersion, nil
	var layouts []mp4.Layout
	for i, g := range groups {
		name := partName(i, len(groups))
		part, layout, err := f.join(ctx, work, name, g)
		if err != nil {
			return Info{}, fmt.Errorf("%s: %w", name, err)
		}
		info.Parts, layouts = append(info.Parts, part), append(layouts, layout)
	}
	for _, p := range info.Parts {
		if ctx.Err() != nil { // moving waits for the disk
			return Info{}, ctx.Err()
		}
		if err := fsutil.MoveDurably(filepath.Join(work, p.File), filepath.Join(job.Dir, p.File), fileMode); err != nil {
			return Info{}, err
		}
	}
	b, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return Info{}, err
	}
	if err := fsutil.ReplaceDurably(filepath.Join(job.Dir, InfoFile), append(b, '\n'), fileMode); err != nil {
		return Info{}, err
	}
	return info, fsutil.ReplaceDurably(filepath.Join(job.Dir, IndexFile), index(info.Parts, layouts), fileMode)
}

// restName is a part, or a temporary file of fsutil.
var restName = regexp.MustCompile(`^(recording|part[0-9]+)\.mp4$|^\..+\.tmp$`)

// removeRest deletes the files of a try that didn't get to the index. The
// runs are still there, and the files would take up the space for new ones.
func removeRest(dir, work string) error {
	if err := os.RemoveAll(work); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if restName.MatchString(e.Name()) {
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func (f *Finalizer) space(dir string, runs []recorder.Run) error {
	need := f.Reserve()
	for _, r := range runs {
		need += r.Bytes()
	}
	free, err := f.Free(dir)
	if err != nil {
		return err
	}
	if free < need {
		return fmt.Errorf("%w: %d MB are free, and it takes %d MB", ErrNoSpace, free/1e6, need/1e6)
	}
	return nil
}

// group puts runs together that fit into one file.
func group(runs []recorder.Run) (groups [][]recorder.Run) {
	for i, r := range runs {
		if i == 0 || !recorder.SameFormat(runs[i-1].Tracks, r.Tracks) {
			groups = append(groups, nil)
		}
		last := len(groups) - 1
		groups[last] = append(groups[last], r)
	}
	return groups
}

// join makes one file from runs and checks that everything is in there.
func (f *Finalizer) join(ctx context.Context, work, name string, runs []recorder.Run) (part Part, layout mp4.Layout, err error) {
	var in []ffmpeg.Run
	var bytes, samples int64
	var length time.Duration // the runs one after the other
	for _, r := range runs {
		dir, err := filepath.Rel(work, r.Dir)
		if err != nil {
			return part, layout, err
		}
		init, err := os.ReadFile(filepath.Join(r.Dir, ffmpeg.InitFile))
		if err != nil {
			return part, layout, err
		}
		run := ffmpeg.Run{Dir: dir}
		var media mp4.Media
		for _, s := range r.Segments {
			m, err := measure(ctx, init, filepath.Join(r.Dir, s.Name), s.Bytes)
			if err != nil {
				return part, layout, fmt.Errorf("%s in run %d: %w", s.Name, r.Number, err)
			}
			media.Add(m)
			run.Segments = append(run.Segments, ffmpeg.Segment{Name: s.Name, Duration: s.Length()})
		}
		run.Length = media.End
		in = append(in, run)
		bytes, samples, length = bytes+r.Bytes(), samples+media.Samples, length+media.End
	}
	tracks := runs[0].Tracks
	// Even a slow disk copies a megabyte per second.
	ctx, cancel := context.WithTimeoutCause(ctx, 10*time.Minute+time.Duration(bytes/1e6)*time.Second, errors.New("it takes too long"))
	defer cancel()
	if err := f.Tools.Join(ctx, work, in, hasVideo(tracks), name); err != nil {
		return part, layout, err
	}

	file, err := os.Open(filepath.Join(work, name))
	if err != nil {
		return part, layout, err
	}
	defer file.Close()
	fi, err := file.Stat()
	if err != nil {
		return part, layout, err
	}
	if layout, err = mp4.Read(ctxReader{ctx, file}, fi.Size()); err != nil {
		return part, layout, err
	}
	init := make([]byte, layout.Init)
	if _, err := file.ReadAt(init, 0); err != nil {
		return part, layout, err
	}
	streams, err := f.Tools.Probe(ffmpeg.MP4, init)
	if err != nil {
		return part, layout, err
	}
	if !slices.EqualFunc(tracks, streams, func(t recorder.Track, s ffmpeg.Stream) bool { return t.Type == s.Type && t.Codec == s.Codec }) {
		return part, layout, fmt.Errorf("the file's tracks aren't the recorded ones: %+v", streams)
	}
	if missing := samples - layout.Samples; missing > 0 {
		return part, layout, fmt.Errorf("%d of %d pictures and audio frames are missing in the file", missing, samples)
	}
	got := layout.Duration()
	if (got - length).Abs() > max(time.Second, length/50) {
		return part, layout, fmt.Errorf("the file is %v long instead of %v", got, length)
	}
	return Part{File: name, StartedAt: runs[0].StartedAt, Seconds: got.Seconds(), Bytes: fi.Size(), Tracks: tracks}, layout, nil
}

// measure looks at what is in a segment.
func measure(ctx context.Context, init []byte, path string, size int64) (mp4.Media, error) {
	f, err := os.Open(path)
	if err != nil {
		return mp4.Media{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return mp4.Media{}, err
	}
	if fi.Size() != size {
		return mp4.Media{}, fmt.Errorf("it has %d bytes instead of %d", fi.Size(), size)
	}
	return mp4.Measure(init, ctxReader{ctx, f}, size)
}

// ctxReader stops reading once ctx ends.
type ctxReader struct {
	ctx context.Context
	r   io.ReaderAt
}

func (c ctxReader) ReadAt(b []byte, at int64) (int, error) {
	if c.ctx.Err() != nil {
		return 0, context.Cause(c.ctx)
	}
	return c.r.ReadAt(b, at)
}

func hasVideo(tracks []recorder.Track) bool {
	return slices.ContainsFunc(tracks, func(t recorder.Track) bool { return t.Type == "video" })
}

// Thumbnail makes the picture of a finalized recording, from a tenth into
// its video: by then the end of what was on before is over. If there is one
// already, or no video, it does nothing.
func (f *Finalizer) Thumbnail(ctx context.Context, dir string) error {
	f.thumb.Lock()
	defer f.thumb.Unlock()
	path := filepath.Join(dir, ThumbnailFile)
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	info, ok, err := Load(dir)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("the recording isn't finalized")
	}
	info.Parts = slices.DeleteFunc(info.Parts, func(p Part) bool { return !hasVideo(p.Tracks) })
	at := info.Duration() / 10
	for _, p := range info.Parts {
		if at > p.duration() {
			at -= p.duration()
			continue
		}
		tmp := filepath.Join(dir, "."+ThumbnailFile)
		defer os.Remove(tmp)
		if err := f.Tools.Thumbnail(ctx, filepath.Join(dir, p.File), at, tmp); err != nil {
			return err
		}
		return fsutil.MoveDurably(tmp, path, fileMode)
	}
	return nil
}

// RemoveRuns deletes the runs of a finalized recording. Call it once nobody
// plays them any more.
func RemoveRuns(dir string) error {
	info, ok, err := Load(dir)
	if err == nil && !ok {
		err = errors.New("the recording isn't finalized")
	}
	if err != nil {
		return err
	}
	// They are all there is if something happened to the files.
	for _, p := range info.Parts {
		if fi, err := os.Stat(filepath.Join(dir, p.File)); err != nil {
			return err
		} else if fi.Size() != p.Bytes {
			return fmt.Errorf("%s has %d bytes instead of %d", p.File, fi.Size(), p.Bytes)
		}
	}
	// A crash right after the index may have left the other one.
	return errors.Join(os.RemoveAll(filepath.Join(dir, workDir)), recorder.RemoveRuns(dir))
}

// partName is the name of part i of n.
func partName(i, n int) string {
	if n == 1 {
		return "recording.mp4"
	}
	return fmt.Sprintf("part%d.mp4", i+1)
}

var isPart = regexp.MustCompile(`^(recording|part[0-9]+)\.mp4$`)

// IsPart reports whether a file in a recording's folder is one of its video
// files, by its name.
func IsPart(name string) bool { return isPart.MatchString(name) }
