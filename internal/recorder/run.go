package recorder

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"fibre-recorder/internal/ffmpeg"
	"fibre-recorder/internal/mpegts"
	"fibre-recorder/internal/source"
)

const (
	// A run starts once every track of the programme has shown its format.
	// Some announce audio that stays silent: after silentAfter the run goes
	// without it, and after giveUp with whatever there is.
	silentAfter = 3 * time.Second
	giveUp      = 10 * time.Second
	// settleTime lets the first frames of an MPEG-TS stream come in whole.
	settleTime = time.Second
	// maxSample is how much media is collected: no use waiting for more.
	maxSample = 64 << 20
	// maxTries is how often we look for what a process left behind.
	maxTries = 5
)

// input is what goes into one of ffmpeg's pipes.
type input struct {
	format ffmpeg.Format // "": nothing has come yet
	sample [][]byte      // held back until ffmpeg runs
	size   int           // of sample
}

// lead is what is known about the time before a run.
type lead struct {
	gap     time.Duration // media missing, as far as the source knows
	unknown bool          // it doesn't know
	again   error         // why the stream had to be opened again, if it was
}

// run is one ffmpeg process and the media it writes. First it collects media
// until it's clear what's in there.
type run struct {
	Run
	lead      lead
	since     time.Time        // when its first media came
	info      source.Info      // of the stream it comes from
	programme []int            // the PIDs that belong to it; nil: all
	inputs    [2]input         // by source.Track
	left      []ffmpeg.Skipped // what stage A left out of its pieces

	proc     ffmpeg.Process // nil: still collecting, or from before a restart
	tracks   []ffmpeg.Track
	skipped  []ffmpeg.Skipped
	steady   bool // it went on for a while before it broke
	finished bool // proc is gone, and all it wrote is known
	tries    int  // to find that out
}

// hold keeps data back.
func (in *input) hold(data []byte) {
	in.sample, in.size = append(in.sample, data), in.size+len(data)
}

// take returns what was held back, and lets go of it.
func (in *input) take() [][]byte {
	sample := in.sample
	in.sample, in.size = nil, 0
	return sample
}

// formats is where a run learns whether its tracks have shown their format.
type formats interface {
	Ready() bool      // all of them
	VideoReady() bool // the video
}

// add hands media to the run.
func (r *run) add(track source.Track, init, data []byte) error {
	in := &r.inputs[track]
	if r.proc != nil {
		if in.format == "" {
			return nil // separate audio that came too late for this run
		}
		return r.proc.Write(int(track), data)
	}
	if in.format == "" {
		in.format = ffmpeg.TS
		if init != nil {
			in.format, in.sample = ffmpeg.MP4, [][]byte{init}
		}
	}
	in.hold(data)
	return nil
}

// ready reports whether the run can start. split is where its media comes
// through, nil for fMP4.
func (r *run) ready(now time.Time, split formats) bool {
	waited := now.Sub(r.since)
	switch {
	case waited >= giveUp, r.inputs[source.Main].size+r.inputs[source.Audio].size >= maxSample:
		return true
	case r.info.SeparateAudio && r.inputs[source.Audio].format == "":
		return false
	case split == nil:
		return true
	}
	// HLS segments come whole.
	return split.Ready() && (r.info.HLS || waited >= settleTime) || split.VideoReady() && waited >= silentAfter
}

// start looks at the collected media and starts ffmpeg.
func (r *run) start(runner Runner) error {
	var formats []ffmpeg.Format
	var streams [][]ffmpeg.Stream
	for _, in := range r.inputs {
		if in.format == "" {
			continue
		}
		found, err := runner.Probe(in.format, in.sample...)
		if err != nil {
			return err
		}
		formats, streams = append(formats, in.format), append(streams, found)
	}
	var err error
	if r.tracks, r.skipped, err = ffmpeg.Tracks(streams, r.programme); err != nil {
		return err
	}
	if err := os.MkdirAll(r.Dir, dirMode); err != nil {
		return err
	}
	proc, err := runner.Start(r.Dir, formats, r.tracks)
	if err != nil {
		return errors.Join(err, os.Remove(r.Dir))
	}
	r.proc = proc
	for i := range r.inputs {
		for _, b := range r.inputs[i].take() {
			if err := r.proc.Write(i, b); err != nil {
				return err
			}
		}
	}
	return nil
}

// settle tells split how the run is recorded.
func (r *run) settle(split *mpegts.Splitter) {
	ignored := r.ignored()
	var copied, out []int
	for _, t := range r.tracks {
		if t.Input == int(source.Main) && !ignored[t.ID] {
			copied = append(copied, t.ID)
		}
	}
	for id := range ignored {
		out = append(out, id)
	}
	split.Settle(copied, out)
}

// ignored are the IDs of the main input's streams whose format may change
// without a new run (spec §6.3): those converted, and those left out for
// another reason than being silent.
func (r *run) ignored() map[int]bool {
	ignored := map[int]bool{}
	for _, t := range r.tracks {
		if t.Input == int(source.Main) && t.Convert {
			ignored[t.ID] = true
		}
	}
	for _, s := range r.skipped {
		if s.Input == int(source.Main) && s.Why != ffmpeg.WhySilent {
			ignored[s.ID] = true
		}
	}
	return ignored
}

// deaf reports whether the run had to start without the separate audio.
func (r *run) deaf() bool { return r.proc != nil && r.inputs[source.Audio].format == "" }

// update looks for new segments and reports whether there are any. They
// count once the manifest on the disk has them.
func (r *run) update(runner Runner) (changed bool, err error) {
	gone := false
	select {
	case <-r.proc.Done():
		gone = true
	default:
	}
	segments, err := r.proc.Segments()
	known := len(r.Segments)
	for _, s := range segments[known:] {
		fi, err2 := os.Stat(filepath.Join(r.Dir, s.Name))
		if err2 != nil {
			err = errors.Join(err, err2)
			break
		}
		r.Segments = append(r.Segments, Segment{s.Name, s.Duration.Seconds(), fi.Size()})
	}
	var unclear error // which loses nothing
	if len(r.Segments) > 0 && r.Tracks == nil {
		r.Tracks, unclear = r.describe(runner)
	}
	if len(r.Segments) > known {
		if err2 := r.save(); err2 != nil {
			r.Segments = r.Segments[:known]
			err = errors.Join(err, fmt.Errorf("the manifest can't be written: %w", err2))
		}
		changed = len(r.Segments) > known
	}
	if gone {
		r.tries++
		// What we couldn't read may still be media: look again, and never
		// delete it.
		r.finished = err == nil || r.tries >= maxTries
		if err == nil && len(r.Segments) == 0 {
			err = os.RemoveAll(r.Dir)
		} else if err == nil {
			err = tidy(r.Dir, r.Segments)
		}
	}
	return changed, errors.Join(err, unclear)
}

// describe reads the format of the run's tracks from its init section. If
// that fails, the media is still good: then the tracks are described by
// what went in, as a format of their own.
func (r *run) describe(runner Runner) ([]Track, error) {
	var streams []ffmpeg.Stream
	b, err := os.ReadFile(filepath.Join(r.Dir, ffmpeg.InitFile))
	if err == nil {
		streams, err = runner.Probe(ffmpeg.MP4, b)
	}
	if err == nil && len(streams) != len(r.tracks) {
		err = fmt.Errorf("ffmpeg wrote %d tracks instead of %d", len(streams), len(r.tracks))
	}
	out := make([]Track, len(r.tracks))
	for i, from := range r.tracks {
		s := from.Output()
		if err == nil {
			s = streams[i]
		} else {
			s.Config = "unknown in run " + runName(r.Number)
		}
		out[i] = Track{
			Format: Format{
				Type: s.Type, Codec: s.Codec, Width: s.Width, Height: s.Height,
				SampleRate: s.SampleRate, Channels: s.Channels, Layout: s.Layout, TimeBase: s.TimeBase, Config: s.Config,
			},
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
