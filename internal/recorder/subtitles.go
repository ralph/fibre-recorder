package recorder

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/ralph/fibre-recorder/internal/ffmpeg"
	"github.com/ralph/fibre-recorder/internal/subtitles"
)

const (
	// maxCuesHeld is how many cues of a track wait for their pictures.
	maxCuesHeld = 5000
	// lateCue is how far a cue may lie before the one placed last. ffmpeg
	// closes the stream's jumps from ten seconds on: a cue further back
	// belongs behind a jump that it hasn't come to yet.
	lateCue = 10 * time.Second
)

// SubtitleTrack is a subtitle track of a run.
type SubtitleTrack struct {
	subtitles.Info
	// File is WebVTT in the run's folder, on the run's time. A crash may
	// leave half a cue at its end.
	File string `json:"file"`
}

var isSubtitleFile = regexp.MustCompile(`^subtitles-[0-9]+\.vtt$`)

// captions are the subtitles of a connection. They are read next to ffmpeg,
// and nothing waits for them: whatever goes wrong with them, the recording
// goes on without (decision 56).
type captions struct {
	cancel context.CancelFunc
	gone   sync.WaitGroup
	tracks []*captionTrack
	spans  []span
}

type captionTrack struct {
	subtitles.Info
	mu      sync.Mutex
	arrived []*subtitles.File // not looked at yet
	failed  error             // not told yet

	style  string
	held   []subtitles.Cue // on the stream's clock
	placed time.Duration   // the start of the last one, on the pieces' time
	broken bool            // they can't be written
}

// span is where a run lies on the pieces' time: until the next one.
type span struct {
	run  *run
	from time.Duration
}

// readSubtitles starts to read the subtitles that come with the stream.
func (l *loop) readSubtitles(c read) *captions {
	if len(c.Subtitles) == 0 || l.Fetch == nil {
		return nil
	}
	ctx, cancel := context.WithCancel(l.ctx)
	s := &captions{cancel: cancel}
	for _, info := range c.Subtitles {
		t := &captionTrack{Info: info.Info}
		s.tracks = append(s.tracks, t)
		r := &subtitles.Reader{
			Fetch: l.Fetch, Clock: l.Clock, Header: c.Header, Behind: c.Behind,
			Cues:   func(f *subtitles.File) { t.mu.Lock(); t.arrived = append(t.arrived, f); t.mu.Unlock() },
			Failed: func(err error) { t.mu.Lock(); t.failed = err; t.mu.Unlock() },
		}
		s.gone.Go(func() { r.Read(ctx, info) })
	}
	return s
}

// placeSubtitles gives the cues to the runs whose pictures have come: all of
// them if the connection has ended.
func (l *loop) placeSubtitles(cut *cutting, ended bool) {
	if cut == nil || cut.captions == nil {
		return
	}
	s := cut.captions
	if ended {
		s.cancel()
		s.gone.Wait()
	}
	clock := cut.proc.Clock()
	for _, t := range s.tracks {
		t.mu.Lock()
		arrived, failed := t.arrived, t.failed
		t.arrived, t.failed = nil, nil
		t.mu.Unlock()
		if failed != nil {
			l.once(SubtitlesMissing, describeSubtitles(t.Info, failed))
		}
		for _, f := range arrived {
			t.style = cmp.Or(t.style, f.Style)
			t.held = append(t.held, f.Cues...)
		}
		t.held = slices.DeleteFunc(t.held, func(c subtitles.Cue) bool {
			at, ok := piecesTime(clock, c.Start, cut.end, t.placed-lateCue)
			if !ok {
				return false
			}
			c.Start, c.End = at, at+c.End-c.Start
			if !ended && (c.End > cut.end || !s.started(c)) {
				return false
			}
			c.End = min(c.End, cut.end)
			t.placed = max(t.placed, at)
			if err := s.write(t, c); err != nil && !t.broken {
				t.broken = true
				l.Log.Error("subtitles can't be written", "dir", l.job.Dir, "error", err)
				l.once(SubtitlesMissing, describeSubtitles(t.Info, errors.New("they can't be written to the disk")))
			}
			return true
		})
		if extra := len(t.held) - maxCuesHeld; extra > 0 {
			t.held = slices.Delete(t.held, 0, extra)
		}
	}
}

func describeSubtitles(t subtitles.Info, err error) map[string]any {
	d := map[string]any{"why": err.Error()}
	if t.Language != "" {
		d["language"] = t.Language
	}
	return d
}

// piecesTime is when a moment of the stream's clock is on the pieces' time.
// After a jump, there may be several: the one that counts is the closest to
// now, among those from after on. It's false if there is none (yet).
func piecesTime(clock []ffmpeg.Tick, source, now, after time.Duration) (best time.Duration, ok bool) {
	for i, t := range clock {
		d := (source - t.Source) % subtitles.Wrap
		if d > subtitles.Wrap/2 {
			d -= subtitles.Wrap
		} else if d < -subtitles.Wrap/2 {
			d += subtitles.Wrap
		}
		at := t.Out + d
		if i > 0 && at < t.Out || i+1 < len(clock) && at >= clock[i+1].Out || at < after {
			continue
		}
		if !ok || (at-now).Abs() < (best-now).Abs() {
			best, ok = at, true
		}
	}
	return best, ok
}

// started reports whether the runs that c is shown in have a folder.
func (s *captions) started(c subtitles.Cue) bool {
	return !slices.ContainsFunc(s.spans, func(p span) bool { return p.from < c.End && p.run.proc == nil })
}

// write adds a cue to the runs it's shown in.
func (s *captions) write(t *captionTrack, c subtitles.Cue) error {
	if t.broken {
		return nil
	}
	for i, p := range s.spans {
		part := c
		part.Start = max(c.Start, p.from) - p.from
		part.End = c.End - p.from
		if i+1 < len(s.spans) {
			part.End = min(c.End, s.spans[i+1].from) - p.from
		}
		if part.End <= part.Start || p.run.proc == nil || p.run.finished && len(p.run.Segments) == 0 {
			continue
		}
		if err := p.run.addCue(t, part); err != nil {
			return err
		}
	}
	return nil
}

// addCue writes a cue to the run's file for the track, which it lists in its
// manifest with the first one.
func (r *run) addCue(t *captionTrack, c subtitles.Cue) error {
	var out []byte
	i := slices.IndexFunc(r.Subtitles, func(s SubtitleTrack) bool { return s.Info == t.Info })
	first := i < 0
	if first {
		i = len(r.Subtitles)
		r.Subtitles = append(r.Subtitles, SubtitleTrack{Info: t.Info, File: fmt.Sprintf("subtitles-%d.vtt", i+1)})
		out = subtitles.Header(t.style)
	}
	f, err := os.OpenFile(filepath.Join(r.Dir, r.Subtitles[i].File), os.O_WRONLY|os.O_CREATE|os.O_APPEND, fileMode)
	if err != nil {
		return err
	}
	_, err = f.Write(subtitles.AppendCue(out, c))
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if first && len(r.Segments) > 0 { // else it's saved with the first one
		return r.save()
	}
	return nil
}
