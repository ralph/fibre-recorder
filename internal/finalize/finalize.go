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
	dirMode  = 0o755
	fileMode = 0o644
)

const (
	// retryEvery is how long to wait for space. After another error the
	// wait doubles up to retryMax: each try writes a copy of everything.
	retryEvery = 10 * time.Minute
	retryMax   = 6 * time.Hour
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
	ProbeFile(ctx context.Context, path string) ([]ffmpeg.Stream, error)
	Thumbnail(ctx context.Context, video string, at time.Duration, out string) error
}

// Finalizer finalizes recordings, one at a time: it's the disk that limits
// the speed.
type Finalizer struct {
	Options
	turn chan struct{}
}

// Options configures New. All are required.
type Options struct {
	Tools Tools
	Clock clock.Clock
	Log   *slog.Logger
	// Free is how much space is left where path is: fsutil.Free.
	Free func(path string) (int64, error)
	// Reserve is the free space that has to remain.
	Reserve int64
}

// New returns a Finalizer.
func New(o Options) *Finalizer { return &Finalizer{o, make(chan struct{}, 1)} }

// Job is a recording to finalize.
type Job struct {
	// Dir is the recording's folder. Nobody captures to it any more.
	Dir  string
	Info Info
	// Pending hears why the files can't be made yet, once for each reason.
	// It mustn't block. Optional.
	Pending func(error)
}

// Run finalizes a recording and returns once that's done. What can't be done
// yet is tried again until ctx ends; after a restart, call Run again. If the
// recording was finalized before, it says so right away.
func (f *Finalizer) Run(ctx context.Context, job Job) (Info, error) {
	wait, told := retryEvery, ""
	for {
		info, err := f.try(ctx, job)
		if err == nil || ctx.Err() != nil || errors.Is(err, ErrNoMedia) {
			return info, err
		}
		f.Log.Warn("a recording can't be finalized yet", "dir", job.Dir, "error", err, "retry_in", wait)
		reason := err.Error()
		if errors.Is(err, ErrNoSpace) {
			reason = ErrNoSpace.Error() // the numbers change
		}
		if reason != told && job.Pending != nil {
			job.Pending(err)
		}
		told = reason
		select {
		case <-ctx.Done():
			return Info{}, ctx.Err()
		case <-f.Clock.After(wait):
		}
		if errors.Is(err, ErrNoSpace) {
			wait = retryEvery
		} else {
			wait = min(2*wait, retryMax)
		}
	}
}

func (f *Finalizer) try(ctx context.Context, job Job) (Info, error) {
	select {
	case f.turn <- struct{}{}:
		defer func() { <-f.turn }()
	case <-ctx.Done():
		return Info{}, ctx.Err()
	}
	work := filepath.Join(job.Dir, workDir)
	if err := os.RemoveAll(work); err != nil { // of a try that was cut off
		return Info{}, err
	}
	// Not MkdirAll: if the folder is gone, a disk may be missing.
	if err := os.Mkdir(work, dirMode); err != nil {
		return Info{}, err
	}
	defer os.RemoveAll(work)
	info, ok, err := load(job.Dir)
	if !ok && err == nil {
		info, err = f.make(ctx, job, work)
	}
	if err != nil {
		return Info{}, err
	}
	if !ok {
		f.Log.Info("finalized", "dir", job.Dir, "parts", len(info.Parts), "duration", info.Duration(), "bytes", info.Bytes())
	}
	if err := f.thumbnail(ctx, job.Dir, work, info); err != nil {
		f.Log.Warn("no thumbnail", "dir", job.Dir, "error", err)
	}
	return info, nil
}

// load returns what an earlier try has finished.
func load(dir string) (info Info, ok bool, err error) {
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

// make writes the files. The index is the last one: with it the recording is
// finalized.
func (f *Finalizer) make(ctx context.Context, job Job, work string) (Info, error) {
	runs, err := recorder.Reconcile(job.Dir)
	if err != nil {
		return Info{}, err
	}
	if len(runs) == 0 {
		return Info{}, ErrNoMedia
	}
	if err := removeParts(job.Dir); err != nil {
		return Info{}, err
	}
	if err := f.space(job.Dir, runs); err != nil {
		return Info{}, err
	}
	groups := group(runs)
	info := job.Info
	info.Version, info.Parts = infoVersion, nil
	var layouts []mp4.Layout
	for i, g := range groups {
		name := "recording.mp4"
		if len(groups) > 1 {
			name = fmt.Sprintf("part%d.mp4", i+1)
		}
		part, layout, err := f.join(ctx, work, name, g)
		if err != nil {
			return Info{}, fmt.Errorf("%s: %w", name, err)
		}
		info.Parts, layouts = append(info.Parts, part), append(layouts, layout)
	}
	for _, p := range info.Parts {
		if err := os.Rename(filepath.Join(work, p.File), filepath.Join(job.Dir, p.File)); err != nil {
			return Info{}, err
		}
	}
	b, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return Info{}, err
	}
	// These two also bring the new names to the disk.
	if err := fsutil.ReplaceDurably(filepath.Join(job.Dir, InfoFile), append(b, '\n'), fileMode); err != nil {
		return Info{}, err
	}
	return info, fsutil.ReplaceDurably(filepath.Join(job.Dir, IndexFile), index(info.Parts, layouts), fileMode)
}

var partName = regexp.MustCompile(`^(recording|part[0-9]+)\.mp4$`)

// removeParts deletes the files of a try that didn't get to the index. The
// runs are still there, and the files would take up the space for new ones.
func removeParts(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if partName.MatchString(e.Name()) {
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func (f *Finalizer) space(dir string, runs []recorder.Run) error {
	need := f.Reserve
	for _, r := range runs {
		for _, s := range r.Segments {
			need += s.Bytes
		}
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
func (f *Finalizer) join(ctx context.Context, work, name string, runs []recorder.Run) (Part, mp4.Layout, error) {
	fail := func(err error) (Part, mp4.Layout, error) { return Part{}, mp4.Layout{}, err }
	var in []ffmpeg.Run
	var bytes, samples int64
	var length time.Duration
	for _, r := range runs {
		dir, err := filepath.Rel(work, r.Dir)
		if err != nil {
			return fail(err)
		}
		run := ffmpeg.Run{Init: filepath.Join(dir, ffmpeg.InitFile)}
		for _, s := range r.Segments {
			n, err := read(filepath.Join(r.Dir, s.Name), mp4.Samples)
			if err != nil {
				return fail(fmt.Errorf("%s: %w", filepath.Join(filepath.Base(r.Dir), s.Name), err))
			}
			bytes, samples = bytes+s.Bytes, samples+n
			run.Segments = append(run.Segments, ffmpeg.Segment{Name: filepath.Join(dir, s.Name), Duration: time.Duration(s.Duration * float64(time.Second))})
		}
		in = append(in, run)
		length += r.Duration()
	}
	tracks := runs[0].Tracks
	// Even a slow disk copies a megabyte per second.
	ctx, cancel := context.WithTimeoutCause(ctx, 10*time.Minute+time.Duration(bytes/1e6)*time.Second, errors.New("it takes too long"))
	defer cancel()
	if err := f.Tools.Join(ctx, work, in, hasVideo(tracks), name); err != nil {
		return fail(err)
	}
	path := filepath.Join(work, name)
	streams, err := f.Tools.ProbeFile(ctx, path)
	if err != nil {
		return fail(err)
	}
	if !same(tracks, streams) {
		return fail(fmt.Errorf("the file's tracks aren't the recorded ones: %+v", streams))
	}
	layout, err := read(path, mp4.Read)
	if err != nil {
		return fail(err)
	}
	size, err := settle(path)
	if err != nil {
		return fail(err)
	}
	part := Part{File: name, StartedAt: runs[0].StartedAt, Seconds: duration(layout).Seconds(), Bytes: size, Tracks: tracks}
	// A run's tracks don't all end at the same time, which adds up.
	slack := max(time.Second, length/50, time.Duration(len(runs))*200*time.Millisecond)
	if d := duration(layout) - length; d.Abs() > slack {
		return fail(fmt.Errorf("the file is %v long instead of %v", duration(layout), length))
	}
	if missing := samples - layout.Samples; missing > 0 {
		return fail(fmt.Errorf("%d of %d pictures and audio frames are missing in the file", missing, samples))
	}
	return part, layout, nil
}

func hasVideo(tracks []recorder.Track) bool {
	return slices.ContainsFunc(tracks, func(t recorder.Track) bool { return t.Type == "video" })
}

// same reports whether a file has the tracks it should.
func same(tracks []recorder.Track, streams []ffmpeg.Stream) bool {
	if len(tracks) != len(streams) {
		return false
	}
	for i, t := range tracks {
		if s := streams[i]; s.Type != t.Type || s.Codec != t.Codec {
			return false
		}
	}
	return true
}

// read opens a file for a function that wants to know its size.
func read[T any](path string, with func(r io.ReaderAt, size int64) (T, error)) (out T, err error) {
	f, err := os.Open(path)
	if err != nil {
		return out, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return out, err
	}
	return with(f, fi.Size())
}

// settle brings a file to the disk and returns its size.
func settle(path string) (int64, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return fi.Size(), errors.Join(f.Chmod(fileMode), f.Sync())
}

// thumbnail makes a picture from a tenth into the recording, when the end of
// what was on before is over. If there is one already, or no video, it does
// nothing.
func (f *Finalizer) thumbnail(ctx context.Context, dir, work string, info Info) error {
	if _, err := os.Stat(filepath.Join(dir, ThumbnailFile)); err == nil {
		return nil
	}
	at := info.Duration() / 10
	for _, p := range info.Parts {
		if !hasVideo(p.Tracks) {
			continue
		}
		if at > p.duration() {
			at -= p.duration()
			continue
		}
		tmp := filepath.Join(work, ThumbnailFile)
		if err := f.Tools.Thumbnail(ctx, filepath.Join(dir, p.File), at, tmp); err != nil {
			return err
		}
		return errors.Join(os.Chmod(tmp, fileMode), os.Rename(tmp, filepath.Join(dir, ThumbnailFile)))
	}
	return nil
}

// RemoveRuns deletes the runs of a finalized recording. Call it once nobody
// plays them any more.
func RemoveRuns(dir string) error {
	if _, err := os.Stat(filepath.Join(dir, IndexFile)); err != nil {
		return err
	}
	return recorder.RemoveRuns(dir)
}
