package recorder

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"fibre-recorder/internal/ffmpeg"
	"fibre-recorder/internal/source"
)

// cutDir holds stage A's pieces, below runsDir. They only live until a run
// has them.
const cutDir = "cut"

// cutting is the first ffmpeg stage for one stream of MPEG-TS (decision
// 42h): ffmpeg cuts it into pieces that each start at a keyframe, ffprobe
// tells each piece's format, and each piece goes to the run of its format.
// Go only compares ffprobe's answers.
type cutting struct {
	dir    string
	proc   ffmpeg.Cutter // nil while the start of the stream is collected
	sample [][]byte      // until then
	size   int
	first  read // the first chunk: the pieces' times count from it
	taken  int  // pieces handed on

	streams []ffmpeg.Stream // of the last piece
	format  []string        // of the current run's pieces, by stream
}

// cutChunk takes MPEG-TS for stage A.
func (l *loop) cutChunk(c read) error {
	if l.cut == nil {
		l.cuts++
		dir := filepath.Join(l.job.Dir, runsDir, cutDir, strconv.Itoa(l.cuts))
		if err := os.MkdirAll(dir, dirMode); err != nil {
			return err
		}
		l.cut, l.opened = &cutting{dir: dir, first: c}, l.Clock.Now()
	}
	if l.cut.proc != nil {
		return l.cut.proc.Write(0, c.Data)
	}
	if l.cut.size+len(c.Data) <= maxSample {
		l.cut.sample, l.cut.size = append(l.cut.sample, c.Data), l.cut.size+len(c.Data)
	}
	return nil
}

// stageA starts stage A when it can, hands on its pieces, and starts it
// again if it has to.
func (l *loop) stageA() error {
	if err := l.startCut(false); err != nil {
		return err
	}
	if err := l.cutFailed(); err != nil {
		return err
	}
	again, err := l.takePieces()
	if again && err == nil {
		l.Log.Info("a stream turned up in the programme", "dir", l.job.Dir)
		l.endCut() // the next chunk starts it again
		l.endRun()
	}
	return err
}

// startCut starts stage A once ffprobe tells what to record of what has
// come; if now, with whatever it can.
func (l *loop) startCut(now bool) error {
	cut := l.cut
	if cut == nil || cut.proc != nil || cut.size == 0 {
		return nil
	}
	streams, err := l.Runner.Probe(ffmpeg.TS, cut.sample...)
	if err != nil {
		return nil // not yet: the keyframe timeout ends a stream that never makes sense
	}
	ids, video, ok := pickStreams(streams, l.Clock.Now().Sub(l.opened), now || cut.size >= maxSample)
	if !ok {
		return nil
	}
	proc, err := l.Runner.Cut(cut.dir, ids, video, cut.size)
	if err != nil {
		return err
	}
	cut.proc = proc
	sample := cut.sample
	cut.sample, cut.size = nil, 0
	for _, b := range sample {
		if err := proc.Write(0, b); err != nil {
			return err
		}
	}
	return nil
}

// pickStreams chooses what to record of a transport stream: the audio and
// video of the programme with the first video, or else with the first
// audio. ffmpeg can only cut streams that have shown their format, so this
// waits for all of them as a run does, then goes without those that are
// still silent. A programme with video doesn't start without it.
func pickStreams(streams []ffmpeg.Stream, waited time.Duration, now bool) (ids []int, video, ok bool) {
	media := func(s ffmpeg.Stream) bool { return (s.Type == "video" || s.Type == "audio") && !s.Cover }
	i := slices.IndexFunc(streams, func(s ffmpeg.Stream) bool { return media(s) && s.Type == "video" })
	if i < 0 {
		i = slices.IndexFunc(streams, media)
	}
	if i < 0 {
		return nil, false, false
	}
	programme, all, announced := streams[i].Programme, true, false
	for _, s := range streams {
		if !media(s) || s.Programme != programme {
			continue
		}
		announced = announced || s.Type == "video"
		if !hasFormat(s) {
			all = false
			continue
		}
		ids, video = append(ids, s.ID), video || s.Type == "video"
	}
	ok = len(ids) > 0 && video == announced &&
		(all || video && waited >= silentAfter || waited >= giveUp || now)
	return ids, video, ok
}

// hasFormat reports whether ffprobe knows the format of an audio or video
// stream.
func hasFormat(s ffmpeg.Stream) bool {
	if s.Type == "video" {
		return s.Width > 0
	}
	return s.SampleRate > 0 && s.Channels > 0
}

// takePieces hands on the pieces stage A has finished. It reports whether
// stage A has to start again: a stream turned up that it leaves out.
func (l *loop) takePieces() (again bool, err error) {
	cut := l.cut
	if cut == nil || cut.proc == nil {
		return false, nil
	}
	pieces, err := cut.proc.Pieces()
	for _, p := range pieces[cut.taken:] {
		if err := l.piece(p); err != nil {
			return false, err
		}
		cut.taken++
	}
	return cut.proc.Grew(), err
}

// piece hands one piece to the run of its format, which is a new one if the
// format has changed.
func (l *loop) piece(p ffmpeg.Piece) error {
	cut := l.cut
	path := filepath.Join(cut.dir, p.Name)
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	defer os.Remove(path)
	streams, err := l.Runner.Probe(ffmpeg.TS, data)
	if err != nil {
		// A piece ffprobe can't read is still media for the run it's in.
		l.Log.Warn("a piece of the stream can't be probed", "dir", l.job.Dir, "error", err)
		if l.cur == nil {
			return nil
		}
		return l.cur.add(source.Main, nil, data)
	}
	cut.streams = streams
	if l.cur != nil && changed(cut.format, fingerprint(streams, l.cur), l.cur.proc != nil) {
		l.endRun()
	}
	if l.cur == nil {
		l.cutRun(p)
		cut.format = nil
	}
	cut.format = merge(cut.format, fingerprint(streams, l.cur))
	l.cur.shown, l.cur.videoShown = shown(streams)
	return l.cur.add(source.Main, nil, data)
}

// cutRun begins a run with a piece.
func (l *loop) cutRun(p ffmpeg.Piece) {
	l.begin(l.cut.first, p.Start, nil)
	l.cur.cut = true
}

// settleCut takes the format of the current run anew once it's clear which
// tracks it records: converted and skipped ones don't count.
func (l *loop) settleCut() {
	if l.cut == nil || l.cur == nil {
		return
	}
	for i, f := range fingerprint(l.cut.streams, l.cur) {
		if f == "-" && i < len(l.cut.format) {
			l.cut.format[i] = "-"
		}
	}
}

// endCut lets stage A finish, hands on what it still has and clears up. What
// was collected before it started is cut if it can be.
func (l *loop) endCut() {
	cut := l.cut
	if cut == nil {
		return
	}
	if err := l.startCut(true); err != nil {
		l.note(Internal, err)
	}
	if cut.proc != nil {
		cut.proc.Finish()
		<-cut.proc.Done()
		if _, err := l.takePieces(); err != nil {
			l.note(Internal, err)
		}
	}
	l.cut = nil
	if err := os.RemoveAll(cut.dir); err != nil {
		l.Log.Warn("stage A's pieces can't be deleted", "dir", cut.dir, "error", err)
	}
}

// cutFailed reports why stage A ended by itself, if it did.
func (l *loop) cutFailed() error {
	if l.cut == nil || l.cut.proc == nil {
		return nil
	}
	select {
	case <-l.cut.proc.Done():
		return errors.Join(errors.New("stage A ended"), l.cut.proc.Err())
	default:
		return nil
	}
}

// fingerprint describes each stream of a piece, for changed. Tracks the run
// converts or leaves out (not for being silent) are "-": their changes need
// no new run (spec §6.3). A stream that hasn't shown its format is "".
func fingerprint(streams []ffmpeg.Stream, r *run) []string {
	ignored := map[int]bool{}
	if r != nil && r.proc != nil {
		for _, t := range r.tracks {
			ignored[t.ID] = t.Convert
		}
		for _, s := range r.skipped {
			ignored[s.ID] = s.Why != ffmpeg.WhySilent
		}
	}
	out := make([]string, len(streams))
	for i, s := range streams {
		switch {
		case s.Type != "video" && s.Type != "audio", ignored[s.ID]:
			out[i] = "-"
		case !hasFormat(s):
		case s.Type == "video":
			f := []string{s.Codec, s.Profile, strconv.Itoa(s.Level), strconv.Itoa(s.Width), strconv.Itoa(s.Height)}
			// H.264 PPS stay in the media, and some encoders keep changing
			// them: its decoder configuration doesn't count. HEVC's does.
			if s.Codec != "h264" {
				f = append(f, s.Config)
			}
			out[i] = strings.Join(f, " ")
		default:
			out[i] = fmt.Sprint(s.Codec, " ", s.Profile, " ", s.SampleRate, " ", s.Channels, " ", s.Layout, " ", s.Config)
		}
	}
	return out
}

// changed reports whether a piece's format needs a new run. A stream that
// doesn't show its format in the piece tells nothing. One that shows it for
// the first time is what a run waits for until it starts; after that, it's
// a track that was silent, and a new run can have it.
func changed(old, now []string, started bool) bool {
	if len(old) != len(now) {
		return true
	}
	for i := range old {
		if now[i] != "" && now[i] != old[i] && (started || old[i] != "") {
			return true
		}
	}
	return false
}

// merge is what is known of the run's format after a piece: what it shows,
// and what pieces before showed.
func merge(old, now []string) []string {
	if len(old) != len(now) {
		return now
	}
	out := slices.Clone(now)
	for i := range out {
		out[i] = cmp.Or(out[i], old[i])
	}
	return out
}

// shown reports whether every audio and video stream of a piece has shown
// its format, and whether the video has.
func shown(streams []ffmpeg.Stream) (all, video bool) {
	all = true
	for _, s := range streams {
		if (s.Type == "video" || s.Type == "audio") && !s.Cover {
			all = all && hasFormat(s)
			video = video || s.Type == "video" && hasFormat(s)
		}
	}
	return all, video
}
