package recorder

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"fibre-recorder/internal/ffmpeg"
	"fibre-recorder/internal/mpegts"
	"fibre-recorder/internal/source"
)

const (
	// A run starts once every track of the programme has shown its format.
	// Some announce audio that stays silent: after silentAfter the run goes
	// without it. probeTime bounds everything before the start (spec §6.2).
	silentAfter = 3 * time.Second
	probeTime   = 10 * time.Second
	// settleTime lets the first frames of an MPEG-TS stream come in whole.
	settleTime = time.Second
)

var (
	// errNoMedia is a stream that ffmpeg finds no video or audio in.
	errNoMedia = errors.New("there is nothing in the stream that can be recorded")
	// errInternal is trouble on our side.
	errInternal = errors.New("the recorder has a problem")
)

// input is what goes into one of ffmpeg's pipes.
type input struct {
	format ffmpeg.Format
	sample [][]byte // held back until ffmpeg runs
}

// run is one ffmpeg process and the media it writes. First it collects media
// until it's clear what's in there.
type run struct {
	Run
	since     time.Time        // when its first media came
	splitter  *mpegts.Splitter // nil: fMP4
	programme []int            // the PIDs that belong to it; nil: all
	inputs    [2]input         // by source.Track; Audio only with a format
	separate  bool             // audio comes separately
	whole     bool             // media comes in whole segments

	// gapUnknown means that Gap has to be measured, once it's known where
	// the run before ended.
	gapUnknown bool
	settled    bool  // Gap is final
	again      error // why the stream had to be opened again, if it was

	proc     ffmpeg.Process // nil: still collecting, or from before a restart
	failed   bool           // ffmpeg couldn't be started
	tracks   []ffmpeg.Track
	finished bool // proc is gone
}

// add hands media to the run.
func (r *run) add(track source.Track, c source.Chunk, data []byte) error {
	if r.proc != nil {
		if track == source.Audio && r.inputs[track].format == "" {
			return nil // it came too late for this run
		}
		return r.proc.Write(int(track), data)
	}
	in := &r.inputs[track]
	if in.format == "" {
		in.format = ffmpeg.TS
		if c.Init != nil {
			in.format = ffmpeg.MP4
			in.sample = append(in.sample, c.Init)
		}
	}
	in.sample = append(in.sample, data)
	return nil
}

// ready reports whether the run can start.
func (r *run) ready(now time.Time) bool {
	waited := now.Sub(r.since)
	if waited >= probeTime {
		return true
	}
	if r.separate && r.inputs[source.Audio].format == "" {
		return false
	}
	if r.splitter == nil {
		return true
	}
	return r.splitter.Ready() && (r.whole || waited >= settleTime) || r.splitter.VideoReady() && waited >= silentAfter
}

// start looks at the collected media and starts ffmpeg.
func (r *run) start(ctx context.Context, runner Runner, dir string) (skipped []ffmpeg.Skipped, err error) {
	ctx, cancel := context.WithTimeout(ctx, probeTime)
	defer cancel()
	var formats []ffmpeg.Format
	var streams [][]ffmpeg.Stream
	var samples [][]byte
	for _, in := range r.inputs {
		if in.format == "" {
			continue
		}
		sample := slices.Concat(in.sample...)
		found, err := runner.Probe(ctx, in.format, sample)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errNoMedia, err)
		}
		formats, streams, samples = append(formats, in.format), append(streams, found), append(samples, sample)
	}
	r.tracks, skipped = ffmpeg.Tracks(streams, r.programme)
	if len(r.tracks) == 0 {
		return nil, errNoMedia
	}
	if r.tracks[0].Type != "video" && slices.ContainsFunc(skipped, func(s ffmpeg.Skipped) bool { return s.Type == "video" && s.Why == ffmpeg.WhySilent }) {
		return nil, fmt.Errorf("%w: the video's format isn't clear", errNoMedia) // rather than a recording of the sound
	}
	path := runDir(dir, r.Number)
	if err := os.MkdirAll(path, dirMode); err != nil {
		return nil, fmt.Errorf("%w: %w", errInternal, err)
	}
	proc, err := runner.Start(path, formats, r.tracks)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("%w: %w", errInternal, err), os.Remove(path))
	}
	r.proc = proc
	for i := range r.inputs {
		r.inputs[i].sample = nil
	}
	for i, sample := range samples {
		if err := r.proc.Write(i, sample); err != nil {
			return nil, err
		}
	}
	return skipped, nil
}

// update looks for new segments and reports whether there are any. It must
// be called once more after the process is gone.
func (r *run) update(ctx context.Context, runner Runner, dir string) (changed bool, err error) {
	gone := false
	select {
	case <-r.proc.Done():
		gone = true
	default:
	}
	path := runDir(dir, r.Number)
	segments, err := r.proc.Segments()
	if len(segments) > 0 && r.Tracks == nil {
		var err2 error
		r.Tracks, err2 = r.describe(ctx, runner, filepath.Join(path, ffmpeg.InitFile))
		err = errors.Join(err, err2)
	}
	for _, s := range segments[len(r.Segments):] {
		fi, err2 := os.Stat(filepath.Join(path, s.Name))
		if err2 != nil {
			err = errors.Join(err, err2)
			break
		}
		r.Segments = append(r.Segments, Segment{s.Name, s.Duration.Seconds(), fi.Size()})
		changed = true
	}
	if gone {
		r.finished = true
		if len(r.Segments) == 0 {
			return changed, errors.Join(err, os.RemoveAll(path))
		}
		return changed, errors.Join(err, tidy(path, r.Segments))
	}
	return changed, err
}

// describe reads the format of the run's tracks from its init section. If
// that fails, the media is still good: then the tracks are described by
// what went in, as a format of their own.
func (r *run) describe(ctx context.Context, runner Runner, path string) ([]Track, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTime)
	defer cancel()
	var streams []ffmpeg.Stream
	b, err := os.ReadFile(path)
	if err == nil {
		streams, err = runner.Probe(ctx, ffmpeg.MP4, b)
	}
	if err == nil && len(streams) != len(r.tracks) {
		err = fmt.Errorf("ffmpeg wrote %d tracks instead of %d", len(streams), len(r.tracks))
	}
	out := make([]Track, len(r.tracks))
	for i, from := range r.tracks {
		s := from.Stream
		if err == nil {
			s = streams[i]
		} else {
			s.Config = "unknown in run " + r.name()
		}
		out[i] = Track{
			Type: s.Type, Codec: s.Codec, Width: s.Width, Height: s.Height,
			SampleRate: s.SampleRate, Channels: s.Channels, Layout: s.Layout, TimeBase: s.TimeBase, Config: s.Config,
			Language: from.Language, Converted: from.Convert,
		}
		if !from.Convert {
			out[i].Profile, out[i].Level = from.Profile, max(0, from.Level)
		}
	}
	return out, err
}

func describeStream(s ffmpeg.Stream) map[string]any {
	d := map[string]any{"type": s.Type, "codec": s.Codec}
	if s.Language != "" {
		d["language"] = s.Language
	}
	return d
}

// name is for the log.
func (r *run) name() string {
	return strings.TrimPrefix(runDir("", r.Number), runsDir+string(filepath.Separator))
}
