package recorder

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ralph/fibre-recorder/internal/ffmpeg"
	"github.com/ralph/fibre-recorder/internal/subtitles"
)

const (
	// maxCuesHeld is how many cues of a track wait for their pictures. More
	// aren't read until then.
	maxCuesHeld = 1000
	// maxCueWait is for how much media they do. By then, those that never
	// fit are on a wrong clock.
	maxCueWait = 5 * time.Minute
	// beforeStart is how long before the media the first cues may be.
	beforeStart = time.Minute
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
	arrived chan *subtitles.File // the reader waits while it's full
	failed  chan error

	style  string
	held   []heldCue
	last   time.Duration // the latest start of a cue so far, on the pieces' time
	fits   bool          // one had a place there
	lost   bool          // one never had
	broken bool          // they can't be written
}

// heldCue is a cue that waits for its pictures: on the stream's clock, and
// on the pieces' time once it's placed. since is how far the pieces were when
// it came.
type heldCue struct {
	subtitles.Cue
	placed bool
	since  time.Duration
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
		t := &captionTrack{Info: info.Info, arrived: make(chan *subtitles.File, 4), failed: make(chan error, 1), last: -beforeStart}
		s.tracks = append(s.tracks, t)
		r := &subtitles.Reader{
			Fetch: l.Fetch, Clock: l.Clock, Header: c.Header, Behind: c.Behind,
			Cues: func(f *subtitles.File) {
				select {
				case t.arrived <- f:
				case <-ctx.Done():
				}
			},
			Failed: func(err error) {
				select {
				case t.failed <- err:
				default: // the last one hasn't been told yet
				}
			},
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
		select {
		case err := <-t.failed:
			l.once(SubtitlesMissing, describeSubtitles(t.Info, err))
		default:
		}
		recorded := func(c subtitles.Cue) bool { return ended || l.recorded(s, c) }
		cues := t.place(clock, cut.end, ended, recorded)
		for t.take(cut.end) {
			cues = append(cues, t.place(clock, cut.end, ended, recorded)...)
		}
		if !t.fits && t.lost {
			l.once(SubtitlesMissing, describeSubtitles(t.Info, errors.New("their clock isn't the stream's")))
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

// take takes what has arrived, unless enough cues are waiting. It reports
// whether there was anything.
func (t *captionTrack) take(end time.Duration) bool {
	if len(t.held) >= maxCuesHeld {
		return false
	}
	select {
	case f := <-t.arrived:
		t.style = cmp.Or(t.style, f.Style)
		for _, c := range f.Cues {
			t.held = append(t.held, heldCue{Cue: c, since: end})
		}
		return true
	default:
		return false
	}
}

// place finds the cues' places on the pieces' time, which has come to end,
// and returns those that are over: all that began if it has ended.
func (t *captionTrack) place(clock ffmpeg.Clock, end time.Duration, ended bool, recorded func(subtitles.Cue) bool) (out []subtitles.Cue) {
	kept := t.held[:0]
	for _, h := range t.held {
		if !h.placed {
			if at, ok := clock.At(h.Start, end, t.last-lateCue); ok && at <= end {
				h.Start, h.End, h.placed = at, at+h.End-h.Start, true
				t.last, t.fits = max(t.last, at), true
			}
		}
		// Some stay until further notice: they end here.
		waited := ended || end-h.since > maxCueWait
		c := h.Cue
		c.End = min(c.End, end)
		switch {
		case h.placed && (waited || h.End <= end) && recorded(c):
			out = append(out, c)
		case h.placed || !waited:
			kept = append(kept, h)
		default:
			t.lost = t.lost || !ended
		}
	}
	clear(t.held[len(kept):])
	t.held = kept
	return out
}

func describeSubtitles(t subtitles.Info, err error) map[string]any {
	d := map[string]any{"why": err.Error()}
	if t.Language != "" {
		d["language"] = t.Language
	}
	return d
}

// recorded reports whether the runs that c is shown in have a folder: the
// current one may still wait for ffmpeg.
func (l *loop) recorded(s *captions, c subtitles.Cue) bool {
	if len(s.spans) == 0 {
		return false
	}
	last := s.spans[len(s.spans)-1]
	return last.run != l.cur || last.run.proc != nil || last.from >= c.End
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
