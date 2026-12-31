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
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/ralph/fibre-recorder/internal/clock"
	"github.com/ralph/fibre-recorder/internal/ffmpeg"
	"github.com/ralph/fibre-recorder/internal/fsutil"
	"github.com/ralph/fibre-recorder/internal/recorder"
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
	Measure(ctx context.Context, init []byte, segments []ffmpeg.File) (ffmpeg.Media, error)
	Layout(ctx context.Context, path string) (ffmpeg.Layout, error)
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
	if err := errors.Join(os.RemoveAll(work), removeRest(job.Dir)); err != nil {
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
	var parts []joined
	for i, g := range groups {
		name := partName(i, len(groups))
		p, err := f.join(ctx, work, name, g)
		if err != nil {
			return Info{}, fmt.Errorf("%s: %w", name, err)
		}
		parts = append(parts, p)
	}
	for _, p := range parts {
		if err := move(ctx, work, job.Dir, p.File); err != nil {
			return Info{}, err
		}
	}
	subs, err := f.addSubtitles(ctx, filepath.Join(work, "subtitles"), job.Dir, parts)
	if ctx.Err() != nil {
		return Info{}, ctx.Err()
	}
	if err != nil {
		// A recording is never held up by its subtitles.
		f.Log.Error("the recording gets no subtitles", "dir", job.Dir, "error", err)
		subs = make([][]Subtitles, len(parts))
	}
	info := job.Info
	info.Version, info.Parts = infoVersion, nil
	for i, p := range parts {
		p.Subtitles = subs[i]
		info.Parts = append(info.Parts, p.Part)
	}
	b, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return Info{}, err
	}
	if err := fsutil.ReplaceDurably(filepath.Join(job.Dir, InfoFile), append(b, '\n'), fileMode); err != nil {
		return Info{}, err
	}
	return info, fsutil.ReplaceDurably(filepath.Join(job.Dir, IndexFile), index(parts), fileMode)
}

// move moves a finished file.
func move(ctx context.Context, from, to, name string) error {
	if ctx.Err() != nil { // it waits for the disk
		return ctx.Err()
	}
	return fsutil.MoveDurably(filepath.Join(from, name), filepath.Join(to, name), fileMode)
}

var tmpFile = regexp.MustCompile(`^\..+\.tmp$`) // of fsutil

// removeRest deletes the files of a try that didn't get to the index. The
// runs are still there, and the files would take up the space for new ones.
func removeRest(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if IsMedia(e.Name()) || tmpFile.MatchString(e.Name()) {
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

// joined is a part, and what it was made from.
type joined struct {
	Part
	layout  ffmpeg.Layout
	runs    []recorder.Run
	lengths []time.Duration // of the runs, in the part's file
}

// join makes one file from runs and checks that everything is in there.
func (f *Finalizer) join(ctx context.Context, work, name string, runs []recorder.Run) (joined, error) {
	var in []ffmpeg.Run
	var bytes, samples int64
	var length time.Duration // the runs one after the other
	var lengths []time.Duration
	for _, r := range runs {
		bytes += r.Bytes()
	}
	// Even a slow disk reads and copies a megabyte per second.
	ctx, cancel := context.WithTimeoutCause(ctx, 10*time.Minute+time.Duration(bytes/1e6)*time.Second, errors.New("it takes too long"))
	defer cancel()
	for _, r := range runs {
		dir, err := filepath.Rel(work, r.Dir)
		if err != nil {
			return joined{}, err
		}
		init, err := os.ReadFile(filepath.Join(r.Dir, ffmpeg.InitFile))
		if err != nil {
			return joined{}, err
		}
		run := ffmpeg.Run{Dir: dir}
		var files []ffmpeg.File
		for _, s := range r.Segments {
			files = append(files, ffmpeg.File{Path: filepath.Join(r.Dir, s.Name), Size: s.Bytes})
			run.Segments = append(run.Segments, ffmpeg.Segment{Name: s.Name, Duration: s.Length()})
		}
		media, err := f.Tools.Measure(ctx, init, files)
		if err != nil {
			return joined{}, fmt.Errorf("run %d: %w", r.Number, err)
		}
		run.Length = media.End
		in = append(in, run)
		samples, length, lengths = samples+media.Samples, length+media.End, append(lengths, media.End)
	}
	tracks := runs[0].Tracks
	if err := f.Tools.Join(ctx, work, in, hasVideo(tracks), name); err != nil {
		return joined{}, err
	}

	path := filepath.Join(work, name)
	fi, err := os.Stat(path)
	if err != nil {
		return joined{}, err
	}
	layout, err := f.Tools.Layout(ctx, path)
	if err != nil {
		return joined{}, err
	}
	if !slices.EqualFunc(tracks, layout.Streams, func(t recorder.Track, s ffmpeg.Stream) bool { return t.Type == s.Type && t.Codec == s.Codec }) {
		return joined{}, fmt.Errorf("the file's tracks aren't the recorded ones: %+v", layout.Streams)
	}
	if missing := samples - layout.Samples; missing > 0 {
		return joined{}, fmt.Errorf("%d of %d pictures and audio frames are missing in the file", missing, samples)
	}
	got := layout.Duration()
	if (got - length).Abs() > max(time.Second, length/50) {
		return joined{}, fmt.Errorf("the file is %v long instead of %v", got, length)
	}
	part := Part{File: name, StartedAt: runs[0].StartedAt, Seconds: got.Seconds(), Bytes: fi.Size(), Tracks: tracks}
	return joined{part, layout, runs, lengths}, nil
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

var isMedia = regexp.MustCompile(`^(recording|part[0-9]+)(\.mp4|(\.[a-z0-9-]+)+\.vtt)$|^subtitles(\.[a-z0-9-]+)+\.m3u8$|^master\.m3u8$`)

// IsMedia reports whether a file in a recording's folder is one of its video
// or subtitle files, or a playlist other than the index, by its name.
func IsMedia(name string) bool { return isMedia.MatchString(name) }
