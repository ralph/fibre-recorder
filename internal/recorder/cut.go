package recorder

import (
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

const (
	// cutDir holds stage A's pieces, below runsDir. They only live until a
	// run has them.
	cutDir = "cut"
	// probeSize is how much of a stream ffprobe looks at, at most (its
	// -probesize): the answer won't change after that.
	probeSize = 5_000_000
)

// cutting is the first ffmpeg stage for one stream of MPEG-TS (decision
// 42h): ffmpeg cuts it into pieces that each start at a keyframe, ffprobe
// tells each piece's format, and each piece goes to the run of its format.
// Go only compares ffprobe's answers.
type cutting struct {
	dir   string
	proc  ffmpeg.Cutter // nil while the start of the stream is collected
	held  input         // until then
	first read          // the first chunk: the pieces' times count from it

	// The probe of the start of the stream, and how much it looked at.
	start  []ffmpeg.Stream
	probed int
	left   []ffmpeg.Skipped // what stage A leaves out

	format            map[int]string // of the current run, by stream ID
	ready, videoReady bool           // the last piece showed every track's format, the video's
}

// Ready and VideoReady tell a run whether it can start, as the splitter does.
func (c *cutting) Ready() bool      { return c.ready }
func (c *cutting) VideoReady() bool { return c.videoReady }

// cutChunk takes MPEG-TS for stage A.
func (l *loop) cutChunk(c read) error {
	if l.cut == nil {
		dir := filepath.Join(l.job.Dir, runsDir, cutDir, strconv.Itoa(l.cuts))
		if err := os.MkdirAll(dir, dirMode); err != nil {
			return err
		}
		l.cuts++
		l.cut, l.opened = &cutting{dir: dir, first: c}, l.Clock.Now()
	}
	if l.cut.proc != nil {
		return l.cut.proc.Write(0, c.Data)
	}
	if l.cut.held.size < maxSample { // more can't change what ffprobe says
		l.cut.held.hold(c.Data)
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
	if cut == nil || cut.proc != nil || cut.held.size == 0 {
		return nil
	}
	if cut.held.size > cut.probed && cut.probed < probeSize {
		cut.start, _ = l.Runner.Probe(ffmpeg.TS, cut.held.sample...) // until it can: the keyframe timeout ends a stream that never does
		cut.probed = cut.held.size
	}
	tracks, left, ok := pickStreams(cut.start, l.Clock.Now().Sub(l.opened), now || cut.held.size >= maxSample)
	if !ok {
		return nil
	}
	ids := make([]int, len(tracks))
	for i, t := range tracks {
		ids[i] = t.ID
	}
	proc, err := l.Runner.Cut(cut.dir, ids, tracks[0].Type == "video", min(cut.probed, probeSize))
	if err != nil {
		return err
	}
	cut.proc, cut.left = proc, left
	for _, b := range cut.held.take() {
		if err := proc.Write(0, b); err != nil {
			return err
		}
	}
	return nil
}

// pickStreams chooses what stage A cuts: what ffmpeg.Tracks picks of the
// programme with the first video, or else with the first audio. ffmpeg can
// only cut streams whose format it knows, so this waits for all of them as
// a run does, then goes without those that are still silent.
func pickStreams(streams []ffmpeg.Stream, waited time.Duration, now bool) (tracks []ffmpeg.Track, left []ffmpeg.Skipped, ok bool) {
	i := slices.IndexFunc(streams, func(s ffmpeg.Stream) bool { return s.Type == "video" && !s.Cover })
	if i < 0 {
		i = slices.IndexFunc(streams, func(s ffmpeg.Stream) bool { return s.Type == "audio" })
	}
	if i < 0 {
		return nil, nil, false
	}
	var programme []int
	for _, s := range streams {
		if s.Programme == streams[i].Programme {
			programme = append(programme, s.ID)
		}
	}
	tracks, left, err := ffmpeg.Tracks([][]ffmpeg.Stream{streams}, programme)
	if err != nil {
		return nil, nil, false
	}
	silent := slices.ContainsFunc(left, func(s ffmpeg.Skipped) bool { return s.Why == ffmpeg.WhySilent })
	video := tracks[0].Type == "video" // Tracks has it first
	return tracks, left, !silent || video && waited >= silentAfter || waited >= giveUp || now
}

// takePieces hands on the pieces stage A has finished. It reports whether
// stage A has to start again: a stream turned up that it leaves out.
func (l *loop) takePieces() (again bool, err error) {
	cut := l.cut
	if cut == nil || cut.proc == nil {
		return false, nil
	}
	pieces, err := cut.proc.Pieces()
	for _, p := range pieces {
		if err := l.piece(p); err != nil {
			return false, err
		}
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
	format := fingerprint(streams)
	if l.cur != nil {
		var ignored map[int]bool
		if l.cur.proc != nil {
			ignored = l.cur.ignored()
		}
		if changed(cut.format, format, ignored) {
			l.endRun()
		}
	}
	if l.cur == nil {
		l.begin(cut.first, p.Start, nil)
		l.cur.left, cut.format = cut.left, map[int]string{}
	}
	for id, f := range format {
		if f != "" || cut.format[id] == "" {
			cut.format[id] = f
		}
	}
	cut.ready, cut.videoReady = true, false
	for _, s := range streams {
		cut.ready = cut.ready && s.HasFormat()
		cut.videoReady = cut.videoReady || s.Type == "video" && s.HasFormat()
	}
	return l.cur.add(source.Main, nil, data)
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

// fingerprint describes each stream of a piece, by ID, for changed: "" if
// it hasn't shown its format.
func fingerprint(streams []ffmpeg.Stream) map[int]string {
	out := make(map[int]string, len(streams))
	for _, s := range streams {
		switch {
		case !s.HasFormat():
			out[s.ID] = ""
		case s.Type == "video":
			f := []string{s.Codec, s.Profile, strconv.Itoa(s.Level), strconv.Itoa(s.Width), strconv.Itoa(s.Height)}
			// H.264 PPS stay in the media, and some encoders keep changing
			// them: its decoder configuration doesn't count. HEVC's does.
			if s.Codec != "h264" {
				f = append(f, s.Config)
			}
			out[s.ID] = strings.Join(f, " ")
		default:
			out[s.ID] = fmt.Sprint(s.Codec, " ", s.Profile, " ", s.SampleRate, " ", s.Channels, " ", s.Layout, " ", s.Config)
		}
	}
	return out
}

// changed reports whether a piece's format needs a new run: another set of
// streams, or another format of a stream. One that doesn't show its format
// in the piece, or didn't before, tells nothing; nor does one the run
// ignores (spec §6.3).
func changed(old, now map[int]string, ignored map[int]bool) bool {
	if len(old) != len(now) {
		return true
	}
	for id, f := range now {
		o, ok := old[id]
		switch {
		case !ok:
			return true
		case f == "" || o == "" || ignored[id]:
		case f != o:
			return true
		}
	}
	return false
}
