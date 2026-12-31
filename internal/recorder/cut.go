package recorder

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/ralph/fibre-recorder/internal/egress"
	"github.com/ralph/fibre-recorder/internal/ffmpeg"
)

const (
	// cutDir holds stage A's pieces, below runsDir. They only live until a
	// run has them.
	cutDir = "cut"
	// maxBatch is how many pieces one tick hands on: the loop has more to
	// do, such as seeing that a run's ffmpeg has ended.
	maxBatch = 16
	// drainTime is how long stage A's last pieces may take when it ends.
	drainTime = 15 * time.Second
	// maxPiece is the most a piece may hold. keyframeTime ends a stream
	// without keyframes long before.
	maxPiece = 256 << 20
	// maxJump is how far apart two pieces of an HLS stream may be without
	// a gap between them. ffmpeg closes jumps of more than ten seconds, and
	// keeps those shorter, such as a segment that couldn't be loaded. In
	// MPEG-TS that Go pipes in, a jump is the stream's own: nothing is lost.
	maxJump = 500 * time.Millisecond
	// maxDoubt is how long a stream may come without its format before its
	// codec counts as changed. LATM sound tells its format only every so
	// many frames, and a short piece may have none of them.
	maxDoubt = 2 * time.Second
)

var (
	// errSource is stage A failing to read an HLS stream: the source's
	// fault, as far as we can tell.
	errSource = errors.New("ffmpeg can't read the stream")
	// errRestart is stage A having to start again on an HLS stream.
	errRestart = errors.New("stage A starts again")
)

// cutErr says what stage A's error means: nil if it read a stream to its
// end, the source's fault if it read the stream itself.
func (c *cutting) cutErr(err error) (Reason, error) {
	switch {
	case err == nil || c.hls && errors.Is(err, io.EOF):
		return "", nil
	case c.hls:
		return SourceUnavailable, fmt.Errorf("%w: %w", errSource, err)
	}
	return Internal, err
}

// cutting is the first ffmpeg stage for one stream of MPEG-TS (decision
// 42h): ffmpeg cuts it into pieces that each start at a keyframe, ffprobe
// tells each piece's format, and each piece goes to the run of its format.
// Go only compares ffprobe's answers.
type cutting struct {
	dir    string
	proc   ffmpeg.Cutter // nil while the start of the stream is collected
	held   buffer        // until then
	first  read          // the first chunk, without its media: the pieces' times count from it
	hls    bool          // it reads the stream itself, not what Go pipes in
	revoke func()        // ends the proxy's grant, for HLS
	// captions are the subtitles that came with an HLS stream, or nil.
	captions *captions

	// The probe of the start of the stream, how much it looked at, and how
	// much the last try had.
	start         []ffmpeg.Stream
	probed, tried int
	left          []ffmpeg.Skipped // what stage A leaves out

	pending []ffmpeg.Piece // finished, not handed on yet
	last    time.Time      // when stage A started or last finished a piece
	end     time.Duration  // of the last piece
	good    map[int]bool   // the streams that showed their format since stage A started
	// broken means stage A cut a stream as what it no longer is: its codec
	// changed. Nothing it cuts from then on is any use.
	broken bool
	// doubt holds pieces back, in order, from the first with a stream's
	// packets but not its format: too few of them for ffprobe to tell, or a
	// changed codec. What comes after shows which.
	doubt     []held
	doubtLen  time.Duration // their media
	doubtSize int           // their bytes

	format            map[int]string // of the current run, by stream ID
	ready, videoReady bool           // the last piece showed every track's format, the video's
}

// held is a piece probed, and maybe held back.
type held struct {
	ffmpeg.Piece
	data    []byte
	streams []ffmpeg.Stream
	unread  bool         // ffprobe couldn't read it
	unsure  map[int]bool // the streams it lacks the format of, until a later piece shows it
}

// newCut gets stage A ready for the connection c is the first chunk of.
func (l *loop) newCut(c read) error {
	dir := filepath.Join(l.job.Dir, runsDir, cutDir, strconv.Itoa(l.cuts))
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return err
	}
	l.cuts++
	first := c
	first.Data, first.Playlist = nil, nil
	l.cut, l.opened = &cutting{dir: dir, first: first, good: map[int]bool{}}, l.Clock.Now()
	return nil
}

// cutPlaylist has stage A read an HLS stream that the source handed over:
// ffmpeg gets its playlist from the egress proxy.
func (l *loop) cutPlaylist(c read) error {
	if l.Proxy == nil {
		return errors.New("no proxy for ffmpeg to read HLS through")
	}
	if err := l.newCut(c); err != nil {
		return err
	}
	proxy, revoke := l.Proxy.Grant(c.Playlist, c.Header)
	l.cut.hls, l.cut.revoke = true, revoke
	proc, err := l.Runner.Cut(l.cut.dir, ffmpeg.CutStreams{URL: egress.PlaylistURL, Proxy: proxy})
	if err != nil {
		revoke()
		l.cut.revoke = nil
		return err
	}
	l.cut.proc, l.cut.last = proc, l.Clock.Now()
	l.cut.captions = l.readSubtitles(c)
	return nil
}

// cutChunk takes MPEG-TS for stage A.
func (l *loop) cutChunk(c read) error {
	if l.cut == nil {
		if err := l.newCut(c); err != nil {
			return err
		}
	}
	if l.cut.proc != nil {
		return l.cut.proc.Write(c.Data)
	}
	l.cut.held.hold(c.Data)
	if l.cut.held.size < maxSample {
		return nil
	}
	// More can't change what ffprobe says: start with what there is.
	if err := l.startCut(true); err != nil {
		return err
	}
	if l.cut.proc == nil {
		return fmt.Errorf("%w: nothing to record in the first %d MiB", ffmpeg.ErrNoMedia, maxSample>>20)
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
	again, err := l.takePieces(maxBatch, time.Time{})
	if again && err == nil {
		why := "a stream turned up in the programme"
		if l.cut.broken {
			why = "a stream's codec changed"
		}
		if l.cut.hls {
			// The source handed the stream over: only a new connection
			// starts stage A again, after the usual wait.
			l.lead.unknown = true // what stage A still had is lost
			return fmt.Errorf("%w: %s", errRestart, why)
		}
		l.Log.Info(why, "dir", l.job.Dir)
		l.endCut() // the next chunk starts it again
		l.endRun()
		// What stage A still had, or had cut wrongly, is lost.
		l.lead.unknown = true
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
	// ffprobe looks again at twice as much while what it says isn't
	// enough, and after it failed. keyframeTime ends a stream that never
	// shows enough.
	if cut.held.size >= 2*cut.tried || now && cut.held.size > cut.tried {
		cut.tried = cut.held.size
		if streams, err := l.Runner.Probe(ffmpeg.TS, cut.held.sample...); err == nil {
			cut.start, cut.probed = streams, cut.held.size
		}
	}
	tracks, left, ok := pickStreams(cut.start, l.Clock.Now().Sub(l.opened), now)
	if !ok {
		return nil
	}
	s := ffmpeg.CutStreams{Video: tracks[0].Type == "video", Probed: cut.probed}
	for _, t := range tracks {
		s.IDs = append(s.IDs, t.ID)
	}
	for _, st := range cut.start {
		s.Known = append(s.Known, st.ID)
	}
	proc, err := l.Runner.Cut(cut.dir, s)
	if err != nil {
		return err
	}
	cut.proc, cut.left, cut.last = proc, left, l.Clock.Now()
	for _, b := range cut.held.take() {
		if err := proc.Write(b); err != nil {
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
	var p int // programmes may share a stream: the first of its own
	if ps := streams[i].Programmes; len(ps) > 0 {
		p = ps[0]
	}
	var programme []int
	for _, s := range streams {
		if slices.Contains(s.Programmes, p) || p == 0 && len(s.Programmes) == 0 {
			programme = append(programme, s.ID)
		}
	}
	tracks, left, err := ffmpeg.Tracks(streams, programme)
	if err != nil {
		return nil, nil, false
	}
	silent := slices.ContainsFunc(left, func(s ffmpeg.Skipped) bool { return s.Why == ffmpeg.WhySilent })
	video := tracks[0].Type == "video" // Tracks has it first
	return tracks, left, !silent || video && waited >= silentAfter || waited >= giveUp || now
}

// takePieces hands on stage A's finished pieces: at most limit of them, or
// all until the deadline (zero: none). It reports whether stage A has to
// start again: a stream turned up that it leaves out, or it cut one wrongly.
func (l *loop) takePieces(limit int, deadline time.Time) (again bool, err error) {
	cut := l.cut
	if cut == nil || cut.proc == nil {
		return false, nil
	}
	pieces, err := cut.proc.Pieces()
	cut.pending = append(cut.pending, pieces...)
	if err != nil {
		return false, err
	}
	for n := 0; len(cut.pending) > 0 && n != limit; n++ {
		if !deadline.IsZero() && !l.Clock.Now().Before(deadline) {
			l.Log.Warn("stage A's last pieces are lost: no time left", "dir", l.job.Dir, "pieces", len(cut.pending))
			l.lead.unknown = true
			cut.pending = nil
			break
		}
		if err := l.piece(cut.pending[0]); err != nil {
			return false, err
		}
		cut.pending = cut.pending[1:]
		// Draining, nothing else starts the run: it keeps no more than
		// it would otherwise.
		if r := l.cur; limit < 0 && r != nil && r.proc == nil && r.held.size >= maxSample {
			if err := l.launch(); err != nil {
				l.note(Internal, err)
			}
		}
	}
	return cut.proc.Grew() || cut.broken, nil
}

// piece takes one piece of stage A's, and places it in a run unless it, or
// one before it, is in doubt.
func (l *loop) piece(p ffmpeg.Piece) error {
	cut := l.cut
	cut.last = l.Clock.Now()
	path := filepath.Join(cut.dir, p.Name)
	defer os.Remove(path)
	if cut.broken {
		return nil
	}
	if info, err := os.Stat(path); err != nil {
		return err
	} else if info.Size() > maxPiece {
		return fmt.Errorf("%w: a piece of %d MiB without a keyframe", ffmpeg.ErrNoMedia, info.Size()>>20)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	streams, err := l.Runner.Probe(ffmpeg.TS, data)
	if err != nil {
		// A piece ffprobe can't read is still media for the run it's in.
		l.Log.Warn("a piece of the stream can't be probed", "dir", l.job.Dir, "error", err)
	}
	h := held{Piece: p, data: data, streams: streams, unread: err != nil}
	for _, s := range streams {
		switch {
		case s.HasFormat():
			cut.good[s.ID] = true
			for _, d := range cut.doubt {
				delete(d.unsure, s.ID)
			}
		case s.Packets > 0 && cut.good[s.ID]:
			// Media, but not as stage A labels it if it stays so for a
			// while: stage A keeps a stream's codec from when it started.
			if h.unsure == nil {
				h.unsure = map[int]bool{}
			}
			h.unsure[s.ID] = true
		}
	}
	if h.unsure == nil && len(cut.doubt) == 0 {
		return l.place(h)
	}
	cut.doubt = append(cut.doubt, h)
	cut.doubtLen += p.End - p.Start
	cut.doubtSize += len(data)
	if err := l.keepDoubt(false); err != nil {
		return err
	}
	// One piece alone may be long or big by itself.
	if len(cut.doubt) > 1 && (cut.doubtLen >= maxDoubt || cut.doubtSize > maxSample) {
		cut.broken = true
		cut.dropDoubt()
	}
	return nil
}

// place hands a piece to the run of its format, which is a new one if the
// format has changed.
func (l *loop) place(h held) error {
	cut, p := l.cut, h.Piece
	if l.cur != nil && l.cur.proc != nil {
		select {
		case <-l.cur.proc.Done(): // the piece starts a new run
			l.Log.Warn("a run's ffmpeg ended", "dir", l.job.Dir, "error", l.cur.proc.Err())
			l.note(Internal, l.cur.proc.Err())
			l.endRun()
			l.lead.unknown = true
		default:
		}
	}
	if jump := p.Start - cut.end; cut.hls && cut.format != nil && jump > maxJump {
		// ffmpeg kept a hole: something is missing there.
		l.endRun()
		l.lead.gap += jump
	}
	if h.unread {
		if l.cur == nil {
			return nil
		}
		cut.end = p.End
		return l.cur.add(h.data)
	}
	format := fingerprint(h.streams)
	cut.end = p.End
	if l.cur != nil {
		started := l.cur.proc != nil
		var ignored map[int]bool
		if started {
			ignored = l.cur.ignored()
		}
		if changed(cut.format, format, ignored, started) {
			l.endRun()
		}
	}
	if l.cur == nil {
		start := cut.begins(p)
		l.begin(cut.first, start-cut.begins(ffmpeg.Piece{}))
		if cut.captions != nil {
			cut.captions.spans = append(cut.captions.spans, span{l.cur, start})
		}
		l.cur.left, cut.format = cut.left, map[int]string{}
	}
	for id, f := range format {
		if f != "" || cut.format[id] == "" {
			cut.format[id] = f
		}
	}
	cut.ready, cut.videoReady = true, false
	for _, s := range h.streams {
		cut.ready = cut.ready && s.HasFormat()
		cut.videoReady = cut.videoReady || s.Type == "video" && s.HasFormat()
	}
	return l.cur.add(h.data)
}

// begins is when a piece's media begins. ffmpeg starts the first one at
// zero, but the media of an HLS stream up to ten seconds later.
func (c *cutting) begins(p ffmpeg.Piece) time.Duration {
	if ticks := c.proc.Clock(); len(ticks) > 0 {
		return max(p.Start, ticks[0].Out)
	}
	return p.Start
}

// keepDoubt hands on the pieces held back that are no longer in doubt, in
// order: a later piece showed the formats they lacked. With all, it hands
// them all on: nothing after them says otherwise.
func (l *loop) keepDoubt(all bool) error {
	cut := l.cut
	for len(cut.doubt) > 0 && (all || len(cut.doubt[0].unsure) == 0) {
		h := cut.doubt[0]
		cut.doubt[0] = held{} // its media goes once the run has it
		cut.doubt = cut.doubt[1:]
		if len(cut.doubt) == 0 {
			cut.doubt = nil
		}
		cut.doubtLen -= h.End - h.Start
		cut.doubtSize -= len(h.data)
		if err := l.place(h); err != nil {
			return err
		}
	}
	return nil
}

func (c *cutting) dropDoubt() { c.doubt, c.doubtLen, c.doubtSize = nil, 0, 0 }

// endCut lets stage A finish, hands on what it still has and clears up. What
// was collected before it started is cut if it can be.
func (l *loop) endCut() {
	cut := l.cut
	if cut == nil {
		return
	}
	if err := l.startCut(true); err != nil {
		l.note(Internal, err)
	} else if cut.proc == nil && cut.held.size > 0 {
		l.note(UnsupportedFormat, fmt.Errorf("%w: nothing to record", ffmpeg.ErrNoMedia))
	}
	if cut.proc != nil {
		cut.proc.Finish()
		<-cut.proc.Done()
		if cut.revoke != nil { // ffmpeg has gone: what's left is local
			cut.revoke()
			cut.revoke = nil
		}
		if reason, err := cut.cutErr(cut.proc.Err()); err != nil {
			l.Log.Warn("stage A failed", "dir", l.job.Dir, "error", err)
			l.note(reason, err)
			l.lead.unknown = true
		}
		if _, err := l.takePieces(-1, l.Clock.Now().Add(drainTime)); err != nil {
			l.note(Internal, err)
		}
	}
	if !cut.broken {
		if err := l.keepDoubt(true); err != nil {
			l.note(Internal, err)
		}
	}
	if cut.revoke != nil {
		cut.revoke()
	}
	l.cut = nil
	if err := os.RemoveAll(cut.dir); err != nil {
		l.Log.Warn("stage A's pieces can't be deleted", "dir", cut.dir, "error", err)
	}
}

// cutFailed reports why stage A ended by itself, if it did, or why it should
// end.
func (l *loop) cutFailed() error {
	if l.cut == nil || l.cut.proc == nil {
		return nil
	}
	select {
	case <-l.cut.proc.Done():
		err := l.cut.proc.Err()
		if !l.cut.hls {
			return errors.Join(errors.New("stage A ended"), err)
		}
		if _, err := l.cut.cutErr(err); err != nil {
			return err
		}
		return fmt.Errorf("%w: %w", errSource, io.EOF) // the end of the stream
	default:
	}
	if l.Clock.Now().Sub(l.cut.last) >= keyframeTime {
		return fmt.Errorf("%w: no keyframe for %v", ffmpeg.ErrNoMedia, keyframeTime)
	}
	return nil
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
			// The decoder configuration counts whole: ffprobe doesn't tell
			// an SPS from a PPS. A new PPS makes a needless run.
			out[s.ID] = fmt.Sprint(s.Codec, " ", s.Profile, " ", s.Level, " ", s.Width, " ", s.Height, " ", s.Config)
		default:
			out[s.ID] = fmt.Sprint(s.Codec, " ", s.Profile, " ", s.SampleRate, " ", s.Channels, " ", s.Layout, " ", s.Config)
		}
	}
	return out
}

// changed reports whether a piece's format needs a new run: another set of
// streams, or another format of a stream. One that doesn't show its format
// in the piece tells nothing; nor does one the run ignores (spec §6.3). One
// that shows it for the first time does once the run has started: it went
// without it.
func changed(old, now map[int]string, ignored map[int]bool, started bool) bool {
	if len(old) != len(now) {
		return true
	}
	for id, f := range now {
		o, ok := old[id]
		switch {
		case !ok:
			return true
		case f == "" || ignored[id]:
		case o == "":
			if started {
				return true
			}
		case f != o:
			return true
		}
	}
	return false
}
