package recorder

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"fibre-recorder/internal/ffmpeg"
	"fibre-recorder/internal/fsutil"
	"fibre-recorder/internal/mediatime"
	"fibre-recorder/internal/mpegts"
	"fibre-recorder/internal/source"
)

const (
	tick      = 500 * time.Millisecond // to look for segments and at the time
	diskEvery = 10 * time.Second
	// After an error: firstWait, doubled each time up to maxWait, until a
	// run has media again (spec §6.3).
	firstWait = time.Second
	maxWait   = 30 * time.Second
	// A stream with its own clock lags behind ours. Its end is waited for
	// this long, and a clock further off than that isn't believed.
	maxLag = 2 * time.Minute
	// refreshEvery limits how often an unreachable stream makes us load the
	// playlist again.
	refreshEvery = 15 * time.Minute
	// minGap is the shortest gap worth an event.
	minGap = time.Second
)

// loop is the state of a capture. Everything runs in one goroutine, except
// for reading the source.
type loop struct {
	*Recorder
	ctx context.Context
	job Job
	c   *Capture

	runs []*run // in order, with those from before a restart
	cur  *run   // what media goes to; in runs once ffmpeg runs
	next int    // number of the next run

	feed     *feed
	split    *mpegts.Splitter
	retry    <-chan time.Time
	failures int
	idle     bool      // the connection hasn't delivered anything yet
	refresh  time.Time // the last time
	again    error     // why the stream is opened again; nil: it isn't
	gap      time.Duration
	unknown  bool // gap isn't known

	dated   bool // the stream has a clock we believe
	judged  bool // we know whether it has
	reached bool // and it has passed the end

	started  bool
	told     map[string]bool // events that are sent once
	lastErr  error
	fatal    error
	diskFull bool
	diskNext time.Time
}

// capture runs a job to its end.
func capture(ctx context.Context, r *Recorder, job Job, c *Capture) Result {
	l := &loop{Recorder: r, ctx: ctx, job: job, c: c, next: 1, told: map[string]bool{}}
	defer job.Source.Close()
	err := os.MkdirAll(filepath.Join(job.Dir, runsDir), dirMode)
	var before []Run
	if err == nil {
		before, err = LoadRuns(job.Dir)
	}
	if err != nil {
		return Result{Outcome: Failed, Reasons: []Reason{Internal}, Err: err}
	}
	for _, b := range before {
		l.runs = append(l.runs, &run{Run: b, finished: true, settled: true})
		l.next = b.Number + 1
		l.started, l.unknown, l.again = true, true, errors.New("the recorder was restarted")
	}
	l.checkDisk()
	if !l.over() {
		l.connect()
	}
	timer := l.Clock.After(tick)
	for !l.over() {
		var chunks <-chan read
		if l.feed != nil {
			chunks = l.feed.chunks
		}
		var gone <-chan struct{}
		if l.cur != nil && l.cur.proc != nil {
			gone = l.cur.proc.Done()
		}
		select {
		case <-ctx.Done():
		case <-l.retry:
			l.retry = nil
			l.connect()
		case got := <-chunks:
			if l.over() {
				break
			}
			if got.err != nil {
				l.broken(got.err)
			} else if err := l.chunk(got); err != nil {
				l.broken(err)
			}
		case <-gone:
			l.broken(fmt.Errorf("%w: %w", errInternal, l.cur.proc.Err()))
		case <-timer:
			timer = l.Clock.After(tick)
			l.startRun()
			l.update(false)
			l.checkDisk()
		}
	}
	return l.finish()
}

// over reports whether capture ends now.
func (l *loop) over() bool { return l.ctx.Err() != nil || l.complete() }

// complete reports whether there's nothing left to capture.
func (l *loop) complete() bool {
	end, stopped := l.c.target()
	now := l.Clock.Now()
	if l.dated {
		end = end.Add(maxLag)
	}
	return stopped || l.fatal != nil || l.diskFull || l.reached || !now.Before(end)
}

// A feed reads one connection of the source.
type feed struct {
	chunks chan read
	cancel context.CancelFunc
	exited chan struct{}
}

type read struct {
	source.Chunk
	info source.Info
	err  error // the last one
}

func (l *loop) connect() {
	ctx, cancel := context.WithCancel(l.ctx)
	f := &feed{make(chan read), cancel, make(chan struct{})}
	var refresh func(context.Context) error
	if now := l.Clock.Now(); l.idle && l.failures > 0 && l.job.Refresh != nil && now.Sub(l.refresh) >= refreshEvery {
		refresh, l.refresh = l.job.Refresh, now
	}
	src, log := l.job.Source, l.Log
	l.feed, l.idle = f, true
	go func() {
		defer close(f.exited)
		if refresh != nil {
			if err := refresh(ctx); err != nil {
				log.Warn("the playlist of the stream couldn't be loaded again", "error", err)
			}
		}
		for {
			c, err := src.Next(ctx)
			select {
			case f.chunks <- read{c, src.Info(), err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
}

func (l *loop) disconnect() {
	if l.feed == nil {
		return
	}
	l.feed.cancel()
	<-l.feed.exited
	l.job.Source.Close()
	l.feed = nil
}

// broken ends the run and the connection after an error, and tries again
// later.
func (l *loop) broken(err error) {
	l.disconnect()
	l.endStream()
	if l.ctx.Err() != nil {
		return
	}
	l.lastErr = err
	if errors.Is(err, source.ErrUnsupported) {
		l.fatal = err
		return
	}
	wait := min(firstWait<<min(l.failures, 10), maxWait)
	l.failures++
	l.Log.Warn("the recording is interrupted", "dir", l.job.Dir, "error", err, "retry_in", wait)
	if l.again == nil {
		l.again = err
	}
	l.unknown = true
	l.retry = l.Clock.After(wait)
}

// chunk takes media from the source.
func (l *loop) chunk(c read) error {
	l.idle = false
	now := l.Clock.Now()
	if !c.Time.IsZero() {
		if !l.judged {
			l.judged, l.dated = true, now.Sub(c.Time).Abs() <= maxLag
			if !l.dated {
				l.Log.Warn("the stream's clock is off, using ours", "dir", l.job.Dir, "by", now.Sub(c.Time).Round(time.Second))
			}
		}
		if end, _ := l.c.target(); l.dated && !c.Time.Before(end) {
			l.reached = l.reached || c.Track == source.Main
			return nil
		}
	}
	if c.Track == source.Audio {
		if l.cur == nil {
			return nil
		}
		return l.cur.add(source.Audio, c.Chunk, c.Data)
	}
	if c.Boundary {
		l.endStream()
		if !l.unknown { // else there's more missing than the source knows of
			l.gap, l.unknown = l.gap+c.Gap, c.GapUnknown
		}
	}
	if c.Init != nil {
		if l.cur == nil {
			l.newRun(c, l.start(c, 0))
		}
		err := l.cur.add(source.Main, c.Chunk, c.Data)
		l.startRun()
		return err
	}
	if l.split == nil {
		l.split = &mpegts.Splitter{}
	}
	for _, part := range l.split.Push(c.Data) {
		if part.Changed {
			l.endRun()
			offset := time.Duration(0)
			if a, ok := mediatime.First(nil, c.Data); ok {
				if b, ok := mediatime.First(nil, part.Data); ok {
					offset = min(max(b.Sub(a), 0), c.Duration)
				}
			}
			l.newRun(c, l.start(c, offset))
			l.cur.splitter, l.cur.programme = l.split, part.Programme
		}
		if l.cur == nil {
			continue // before the first keyframe
		}
		if err := l.cur.add(source.Main, c.Chunk, part.Data); err != nil {
			return err
		}
	}
	l.startRun()
	return nil
}

// start is when the media at an offset in a chunk was on air.
func (l *loop) start(c read, offset time.Duration) time.Time {
	if l.dated && !c.Time.IsZero() {
		return c.Time.Add(offset)
	}
	return l.Clock.Now().Add(offset - c.Duration) // it arrived once it was over
}

func (l *loop) newRun(c read, start time.Time) {
	r := &run{
		Run:      Run{Number: l.next, Manifest: Manifest{Version: 1, StartedAt: start, Dated: l.dated && !c.Time.IsZero()}},
		since:    l.Clock.Now(),
		separate: c.info.SeparateAudio,
		whole:    c.Duration > 0,
		again:    l.again,
	}
	r.Gap, r.gapUnknown = l.gap.Seconds(), l.unknown
	l.gap, l.unknown, l.again = 0, false, nil
	l.next++
	l.cur = r
}

// startRun starts ffmpeg once it's clear what there is to record.
func (l *loop) startRun() {
	if l.cur == nil || l.cur.proc != nil || !l.cur.ready(l.Clock.Now()) {
		return
	}
	if err := l.launch(); err != nil {
		l.broken(err)
	} else if l.cur.splitter != nil {
		l.cur.splitter.Settle()
	}
}

func (l *loop) launch() error {
	r := l.cur
	skipped, err := r.start(context.WithoutCancel(l.ctx), l.Runner, l.job.Dir)
	if r.proc != nil {
		l.runs = append(l.runs, r)
	}
	if err != nil {
		r.failed = true
		return err
	}
	l.Log.Info("recording", "dir", l.job.Dir, "run", r.name(), "tracks", len(r.tracks))
	if !l.started {
		l.started = true
		l.event(Started, nil)
	} else if r.again != nil {
		l.event(Reconnected, map[string]any{"after": r.again.Error()})
	}
	for _, t := range r.tracks {
		if t.Convert {
			l.once(AudioConverted, describeStream(t.Stream))
		}
	}
	for _, s := range skipped {
		d := describeStream(s.Stream)
		d["why"] = s.Why
		l.once(TrackSkipped, d)
	}
	return nil
}

// endStream ends the current run along with the stream it came from.
func (l *loop) endStream() {
	if l.cur != nil && l.cur.splitter != nil {
		if rest := l.cur.splitter.Rest(); len(rest) > 0 {
			l.cur.add(source.Main, source.Chunk{}, rest)
		}
	}
	l.endRun()
	l.split = nil
}

// endRun lets ffmpeg finish the current run. What was collected for one that
// hasn't started yet is recorded if it can be.
func (l *loop) endRun() {
	r := l.cur
	if r == nil {
		return
	}
	if r.proc == nil && !r.failed {
		if err := l.launch(); err != nil {
			l.lastErr = err
		}
	}
	if r.proc != nil {
		r.proc.Finish()
	} else {
		l.lose(r)
	}
	l.cur = nil
}

// lose notes that a run came to nothing, so what it had is missing too.
func (l *loop) lose(r *run) {
	l.unknown = true
	if l.again == nil {
		l.again = r.again
	}
}

func (l *loop) event(kind EventKind, detail map[string]any) {
	if l.job.Event != nil {
		l.job.Event(Event{l.Clock.Now(), kind, detail})
	}
}

// once sends an event unless the same one was sent before.
func (l *loop) once(kind EventKind, detail map[string]any) {
	key := string(kind)
	if detail != nil {
		key = fmt.Sprint(kind, detail) // fmt sorts maps
	}
	if !l.told[key] {
		l.told[key] = true
		l.event(kind, detail)
	}
}

// update looks at what the runs have written. ended is whether the playlist
// is complete after that.
func (l *loop) update(ended bool) {
	changed := ended
	for i := 0; i < len(l.runs); i++ {
		r := l.runs[i]
		if r.finished {
			continue
		}
		more, err := r.update(context.WithoutCancel(l.ctx), l.Runner, l.job.Dir)
		if err != nil {
			l.Log.Error("a run can't be recorded", "dir", l.job.Dir, "run", r.name(), "error", err)
			l.lastErr = err
		}
		if r.finished {
			if err := r.proc.Err(); err != nil && r != l.cur {
				l.Log.Warn("a run didn't end cleanly", "dir", l.job.Dir, "run", r.name(), "error", err)
			}
			if len(r.Segments) == 0 {
				// The next run is the one after the run before.
				l.runs = append(l.runs[:i], l.runs[i+1:]...)
				i--
				if i+1 < len(l.runs) {
					l.runs[i+1].gapUnknown = true
				} else if l.cur != nil && l.cur != r {
					l.cur.gapUnknown = true
				} else {
					l.lose(r)
				}
				continue
			}
		}
		if more {
			changed = true
			if r == l.cur {
				l.failures = 0
			}
		}
		if more || r.finished {
			l.save(r)
		}
	}
	l.settleGaps()
	if !changed {
		return
	}
	// Runs overlap while one finishes, but the playlist only ever grows at
	// its end.
	var list []Run
	var s Status
	s.ApplePlayable = true
	open := false
	for _, r := range l.runs {
		if len(r.Segments) == 0 {
			break
		}
		if !open {
			list = append(list, r.Run)
		}
		open = open || !r.finished
		s.Duration += r.Duration()
		for _, seg := range r.Segments {
			s.Bytes += seg.Bytes
		}
		for _, t := range r.Tracks {
			s.ApplePlayable = s.ApplePlayable && ffmpeg.ApplePlays(t.Type, t.Codec)
		}
	}
	l.c.setStatus(s)
	if len(list) == 0 {
		return
	}
	if err := fsutil.Replace(filepath.Join(l.job.Dir, LiveFile), livePlaylist(list, ended), fileMode); err != nil {
		l.Log.Error("the live playlist can't be written", "dir", l.job.Dir, "error", err)
		l.lastErr = err
	}
}

func (l *loop) save(r *run) {
	if err := r.save(l.job.Dir); err != nil {
		l.Log.Error("a run's manifest can't be written", "dir", l.job.Dir, "run", r.name(), "error", err)
		l.lastErr = err
	}
}

// settleGaps works out what's missing before each run, once the one before
// it has ended, and tells about new parts.
func (l *loop) settleGaps() {
	for i, r := range l.runs {
		if r.settled || len(r.Segments) == 0 || i > 0 && !l.runs[i-1].finished {
			continue
		}
		r.settled = true
		was := r.Gap
		if i == 0 {
			r.Gap = 0 // that's a late start
		} else if before := l.runs[i-1]; r.gapUnknown || before.proc != nil && before.proc.Err() != nil {
			r.Gap = max(0, r.StartedAt.Sub(before.end()).Seconds())
		}
		if r.Gap != was {
			l.save(r)
		}
		if seconds(r.Gap) >= minGap {
			l.event(Gap, map[string]any{"seconds": int(r.Gap + 0.5)})
		}
		if i > 0 && !SameFormat(l.runs[i-1].Tracks, r.Tracks) {
			l.event(PartStarted, nil)
		}
	}
}

func (l *loop) checkDisk() {
	now := l.Clock.Now()
	if now.Before(l.diskNext) {
		return
	}
	l.diskNext = now.Add(diskEvery)
	free, err := l.Free(l.job.Dir)
	if err != nil {
		l.Log.Warn("the free space can't be read", "dir", l.job.Dir, "error", err)
		return
	}
	if free < l.Reserve {
		l.Log.Error("the disk is full, the recording stops", "dir", l.job.Dir, "free", free, "reserve", l.Reserve)
		l.diskFull = true
	}
}

// finish ends the capture: ffmpeg has about 15 s to write what it has.
func (l *loop) finish() Result {
	_, stopped := l.c.target()
	interrupted := !l.complete()
	l.disconnect()
	l.endStream()
	for _, r := range l.runs {
		if r.proc != nil {
			<-r.proc.Done()
		}
	}
	l.update(!interrupted)
	res := Result{Status: l.c.Status(), Interrupted: interrupted, Err: l.lastErr}
	if interrupted {
		return res
	}
	l.judge(&res, stopped)
	return res
}

// judge decides what became of the recording, from the media there is.
func (l *loop) judge(res *Result, stopped bool) {
	all := l.runs
	if l.fatal != nil {
		res.Err = l.fatal
	}
	if len(all) == 0 {
		res.Outcome = Failed
		reason := SourceUnavailable
		switch {
		case l.diskFull:
			reason = DiskFull
		case stopped:
			reason = StoppedByUser
		case errors.Is(res.Err, source.ErrUnsupported), errors.Is(res.Err, errNoMedia):
			reason = UnsupportedFormat
		case errors.Is(res.Err, errInternal):
			reason = Internal
		}
		res.Reasons = []Reason{reason}
		return
	}
	end, _ := l.c.target()
	late := max(0, all[0].StartedAt.Sub(l.job.Start))
	gaps := time.Duration(0)
	for _, r := range all {
		gaps += seconds(r.Gap)
	}
	if !stopped && !l.diskFull {
		gaps += max(0, end.Sub(all[len(all)-1].end()))
	}
	res.Missing = late + gaps
	if stopped {
		res.Reasons = append(res.Reasons, StoppedByUser)
	}
	if l.diskFull {
		res.Reasons = append(res.Reasons, DiskFull)
	}
	if res.Missing > l.Tolerance {
		// Either one alone, or both together.
		if late > l.Tolerance || gaps <= l.Tolerance {
			res.Reasons = append(res.Reasons, LateStart)
		}
		if gaps > l.Tolerance || late <= l.Tolerance {
			res.Reasons = append(res.Reasons, Gaps)
		}
	}
	if l.fatal != nil {
		res.Reasons = append(res.Reasons, UnsupportedFormat)
	}
	res.Outcome = Completed
	if len(res.Reasons) > 0 {
		res.Outcome = Partial
	}
}

var _ Runner = (*ffmpeg.Tools)(nil)
