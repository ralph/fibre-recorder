package recorder

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/ralph/fibre-recorder/internal/subtitles"
)

const (
	// maxCuesHeld is how many cues of a track wait for their pictures.
	maxCuesHeld = 5000
	// maxCueWait is for how much media they do. By then, they never come:
	// the subtitles' clock is wrong.
	maxCueWait = 5 * time.Minute
	// lateCue is how far a cue may lie before the one placed last. ffmpeg
	// closes the stream's jumps from ten seconds on: a cue further back
	// belongs behind a jump that it hasn't come to yet.
	lateCue = 10 * time.Second
)

// SubtitleTrack is a subtitle track of a run.
type SubtitleTrack struct {
	subtitles.Info
	// File is WebVTT in the run's folder, on the run's time. There is none
	// if the track had nothing to show, and a crash may leave half a cue at
	// its end.
	File string `json:"file"`
}

// captions are the subtitles of a connection. They are read next to ffmpeg,
// and nothing waits for them: whatever goes wrong with them, the recording
// goes on without (decision 56).
type captions struct {
	cancel context.CancelFunc
	gone   sync.WaitGroup
	tracks []*captionTrack
	spans  []span
	end    time.Duration // of the pieces, when cues were last placed
}

type captionTrack struct {
	subtitles.Info
	mu      sync.Mutex
	arrived []*subtitles.File // not looked at yet
	failed  error             // not told yet

	style  string
	held   []heldCue
	placed time.Duration // the start of the last one, on the pieces' time
	broken bool          // they can't be written
}

// heldCue is a cue on the stream's clock. since is how far the pieces were
// when it came.
type heldCue struct {
	subtitles.Cue
	since time.Duration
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
	if !ended && cut.end == s.end {
		return // no new pictures
	}
	s.end = cut.end
	clock := cut.proc.Clock()
	for i, t := range s.tracks {
		t.mu.Lock()
		arrived, failed := t.arrived, t.failed
		t.arrived, t.failed = nil, nil
		t.mu.Unlock()
		if failed != nil {
			l.once(SubtitlesMissing, describeSubtitles(t.Info, failed))
		}
		for _, f := range arrived {
			t.style = cmp.Or(t.style, f.Style)
			for _, c := range f.Cues {
				t.held = append(t.held, heldCue{c, cut.end})
			}
		}
		var cues []subtitles.Cue
		t.held = slices.DeleteFunc(t.held, func(h heldCue) bool {
			at, ok := clock.At(h.Start, cut.end, t.placed-lateCue)
			c := h.Cue
			c.Start, c.End = at, at+h.End-h.Start
			if !ok || !ended && (c.End > cut.end || !s.started(c)) {
				return cut.end-h.since > maxCueWait
			}
			c.End = min(c.End, cut.end)
			t.placed = max(t.placed, at)
			cues = append(cues, c)
			return true
		})
		if extra := len(t.held) - maxCuesHeld; extra > 0 {
			t.held = slices.Delete(t.held, 0, extra)
		}
		if t.broken {
			continue
		}
		if err := s.write(i, cues); err != nil {
			t.broken = true
			l.Log.Error("subtitles can't be written", "dir", l.job.Dir, "error", err)
			l.once(SubtitlesMissing, describeSubtitles(t.Info, errors.New("they can't be written to the disk")))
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

// started reports whether the runs that c is shown in have a folder.
func (s *captions) started(c subtitles.Cue) bool {
	return !slices.ContainsFunc(s.spans, func(p span) bool { return p.from < c.End && p.run.proc == nil })
}

// write adds cues to the runs they are shown in.
func (s *captions) write(track int, cues []subtitles.Cue) error {
	for i, p := range s.spans {
		if p.run.proc == nil || p.run.finished && len(p.run.Segments) == 0 {
			continue
		}
		var text []byte
		for _, c := range cues {
			if i+1 < len(s.spans) {
				c.End = min(c.End, s.spans[i+1].from)
			}
			c.Start, c.End = max(c.Start, p.from)-p.from, c.End-p.from
			if c.End > c.Start {
				text = subtitles.AppendCue(text, c)
			}
		}
		if len(text) == 0 {
			continue
		}
		if err := s.list(p.run); err != nil {
			return err
		}
		if err := appendSubtitles(filepath.Join(p.run.Dir, p.run.Subtitles[track].File), s.tracks[track].style, text); err != nil {
			return err
		}
	}
	return nil
}

// list puts all tracks on the run's manifest, before the first file is
// there: what it doesn't list is deleted after a crash.
func (s *captions) list(r *run) error {
	if r.Subtitles != nil {
		return nil
	}
	for i, t := range s.tracks {
		r.Subtitles = append(r.Subtitles, SubtitleTrack{Info: t.Info, File: fmt.Sprintf("subtitles-%d.vtt", i+1)})
	}
	if len(r.Segments) == 0 {
		return nil // it's saved with the first one
	}
	return r.save()
}

func appendSubtitles(path, style string, text []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, fileMode)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err == nil {
		if fi.Size() == 0 {
			text = append(subtitles.Header(style), text...)
		}
		_, err = f.Write(text)
	}
	return errors.Join(err, f.Close())
}
