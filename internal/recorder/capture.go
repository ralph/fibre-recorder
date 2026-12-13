package recorder

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
	// A run this long shows that the stream works: the wait starts over,
	// even if the run was too short for a segment before it ended.
	steady = 5 * time.Second
	// keyframeTime is how long a connection may go without a picture to
	// start with: it's scrambled, or there is no video where there should be.
	keyframeTime = 30 * time.Second
	// A stream with its own clock lags behind ours. Its end is waited for
	// this long, and a clock further off than that isn't believed.
	maxLag = 2 * time.Minute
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
	next int    // number of the next run; each is used once
	lead lead   // to the next run

	feed     *feed
	split    *mpegts.Splitter // of the connection; nil for fMP4
	opened   time.Time        // when split began
	retry    <-chan time.Time
	failures int

	dated   bool // the stream has a clock we believe
	judged  bool // we know whether it has
	reached bool // and it has passed the end

	started  bool
	told     map[string]bool // events that are sent once
	lastErr  error           // the last thing that went wrong,
	reason   Reason          // and what that means for a recording without media
	fatal    bool            // trying again won't help
	diskFull bool
	diskNext time.Time
}

// capture runs a job to its end.
func capture(ctx context.Context, r *Recorder, job Job, c *Capture) Result {
	l := &loop{Recorder: r, ctx: ctx, job: job, c: c, next: 1, told: map[string]bool{}}
	if job.Source != nil {
		defer job.Source.Close()
	}
	err := os.MkdirAll(filepath.Join(job.Dir, runsDir), dirMode)
	var before []Run
	if err == nil {
		before, err = Reconcile(job.Dir)
	}
	if err != nil {
		return Result{Outcome: Failed, Reasons: []Reason{Internal}, Err: err}
	}
	for _, b := range before {
		l.runs = append(l.runs, &run{Run: b, finished: true})
		l.next = b.Number + 1
		l.started, l.lead.again = true, errors.New("the recorder was restarted")
	}
	l.publish(false)
	if !l.over() {
		l.checkDisk()
	}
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
				l.broken(SourceUnavailable, got.err)
			} else if err := l.chunk(got); err != nil {
				l.broken(Internal, err)
			}
		case <-gone:
			l.broken(Internal, l.cur.proc.Err())
		case <-timer:
			timer = l.Clock.After(tick)
			l.startRun()
			if l.split != nil && l.cur == nil && l.Clock.Now().Sub(l.opened) >= keyframeTime {
				l.broken(Internal, fmt.Errorf("%w: no keyframe", ffmpeg.ErrNoMedia))
			}
			if l.update() {
				l.publish(false)
			}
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
	return stopped || l.fatal || l.diskFull || l.reached || !now.Before(end)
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
	src := l.job.Source
	l.feed = f
	l.judged = false // it may be another server
	go func() {
		defer close(f.exited)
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

// note keeps what went wrong, for the verdict.
func (l *loop) note(reason Reason, err error) {
	if errors.Is(err, ffmpeg.ErrNoMedia) || errors.Is(err, source.ErrUnsupported) {
		reason = UnsupportedFormat
	}
	l.reason, l.lastErr = reason, err
}

// broken ends the run and the connection after an error, and tries again
// later.
func (l *loop) broken(reason Reason, err error) {
	l.disconnect()
	if l.ctx.Err() != nil {
		return
	}
	l.note(reason, err)
	if l.cur != nil && l.cur.proc != nil && l.Clock.Now().Sub(l.cur.since) >= steady {
		l.failures = 0
	}
	// If media came but can't be recorded, that says more than the error.
	l.endStream()
	if errors.Is(err, source.ErrUnsupported) {
		l.note(reason, err)
		l.fatal = true
		return
	}
	wait := min(firstWait<<min(l.failures, 10), maxWait)
	l.failures++
	l.Log.Warn("the recording is interrupted", "dir", l.job.Dir, "error", err, "retry_in", wait)
	l.lead.unknown, l.lead.again = true, cmp.Or(l.lead.again, err)
	l.retry = l.Clock.After(wait)
}

// chunk takes media from the source.
func (l *loop) chunk(c read) error {
	if c.Time.IsZero() && !l.judged {
		l.dated = false // unlike the connection before, maybe
	}
	if !c.Time.IsZero() {
		if !l.judged {
			off := l.Clock.Now().Sub(c.Time)
			l.judged, l.dated = true, off.Abs() <= maxLag
			if !l.dated {
				l.Log.Warn("the stream's clock is off, using ours", "dir", l.job.Dir, "by", off.Round(time.Second))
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
		return l.cur.add(source.Audio, c.Init, c.Data)
	}
	if c.Boundary {
		l.endStream()
		l.lead.gap += c.Gap
		l.lead.unknown = l.lead.unknown || c.GapUnknown
	}
	var err error
	if c.Init != nil {
		if l.cur == nil {
			l.newRun(c, 0, nil)
		}
		err = l.cur.add(source.Main, c.Init, c.Data)
	} else {
		if l.split == nil {
			l.split, l.opened = &mpegts.Splitter{}, l.Clock.Now()
		}
		err = l.parts(c, l.split.Push(c.Data))
	}
	if err == nil {
		l.startRun()
	}
	return err
}

// parts hands MPEG-TS to the current run, and to a new one wherever the
// format changes.
func (l *loop) parts(c read, parts []mpegts.Part) error {
	for _, part := range parts {
		if part.Changed {
			l.endRun()
			l.newRun(c, offsetIn(c.Data, part.Data), part.Programme)
		}
		if l.cur == nil {
			continue // before the first keyframe
		}
		if err := l.cur.add(source.Main, nil, part.Data); err != nil {
			return err
		}
	}
	return nil
}

// offsetIn is how long after the start of data a part of it starts.
func offsetIn(data, part []byte) time.Duration {
	a, ok1 := mediatime.First(nil, data)
	b, ok2 := mediatime.First(nil, part)
	if !ok1 || !ok2 {
		return 0
	}
	return max(b.Sub(a), 0)
}

// newRun begins a run with the media at an offset in c.
func (l *loop) newRun(c read, offset time.Duration, programme []int) {
	now := l.Clock.Now()
	offset = min(offset, c.Duration)
	dated := l.dated && !c.Time.IsZero()
	start := now.Add(offset - c.Duration) // a segment comes once it's over
	if dated {
		start = c.Time.Add(offset)
	}
	l.cur = &run{
		Run: Run{
			Number:   l.next,
			Dir:      filepath.Join(l.job.Dir, runsDir, runName(l.next)),
			Manifest: Manifest{Version: 1, StartedAt: start, Dated: dated},
		},
		lead: l.lead, since: now, info: c.info, programme: programme,
	}
	l.lead = lead{}
	l.next++
}

// startRun starts ffmpeg once it's clear what there is to record.
func (l *loop) startRun() {
	if l.cur == nil || l.cur.proc != nil || !l.cur.ready(l.Clock.Now(), l.split) {
		return
	}
	if err := l.launch(); err != nil {
		l.broken(Internal, err)
	} else if l.split != nil {
		l.cur.settle(l.split)
	}
}

// launch starts ffmpeg for the current run, which is gone if that fails.
func (l *loop) launch() error {
	r := l.cur
	err := r.start(l.Runner)
	if r.proc == nil {
		l.cur, l.lead.again = nil, r.lead.again
		return err
	}
	l.runs = append(l.runs, r)
	if err != nil {
		return err
	}
	l.Log.Info("recording", "dir", l.job.Dir, "run", r.Number, "tracks", len(r.tracks))
	if !l.started {
		l.started = true
		l.event(Started, nil)
	} else if r.lead.again != nil {
		l.event(Reconnected, map[string]any{"after": r.lead.again.Error()})
	}
	for _, t := range r.tracks {
		if t.Convert {
			l.once(AudioConverted, describeStream(t.Stream))
		}
	}
	for _, s := range r.skipped {
		d := describeStream(s.Stream)
		d["why"] = s.Why
		l.once(TrackSkipped, d)
	}
	return nil
}

// endStream ends the current run along with the stream it came from.
func (l *loop) endStream() {
	if l.split != nil {
		if l.cur != nil {
			for _, part := range l.split.Flush() {
				l.cur.add(source.Main, nil, part.Data)
			}
		}
		l.split = nil
	}
	l.endRun()
}

// endRun lets ffmpeg finish the current run. What was collected for one that
// hasn't started yet is recorded if it can be.
func (l *loop) endRun() {
	if l.cur != nil && l.cur.proc == nil {
		if err := l.launch(); err != nil {
			l.note(Internal, err)
		}
	}
	if l.cur != nil {
		l.cur.proc.Finish()
		l.cur = nil
	}
}

func (l *loop) event(kind EventKind, detail map[string]any) {
	if l.job.Event != nil {
		l.job.Event(Event{l.Clock.Now(), kind, detail})
	}
}

// once sends an event unless the same one was sent before.
func (l *loop) once(kind EventKind, detail map[string]any) {
	key := fmt.Sprint(kind, detail) // fmt sorts maps
	if !l.told[key] {
		l.told[key] = true
		l.event(kind, detail)
	}
}

// update looks at what the runs have written and reports whether there's
// anything new.
func (l *loop) update() (changed bool) {
	for _, r := range l.runs {
		if r.finished {
			continue
		}
		more, err := r.update(l.Runner)
		if err != nil {
			l.Log.Error("a run can't be recorded as it should", "dir", l.job.Dir, "run", r.Number, "error", err)
			l.note(Internal, err)
		}
		if more && r == l.cur {
			l.failures = 0
		}
		if r.finished && r != l.cur {
			if err := r.proc.Err(); err != nil {
				l.Log.Warn("a run didn't end cleanly", "dir", l.job.Dir, "run", r.Number, "error", err)
			}
		}
		if more {
			l.save(r)
		}
		changed = changed || more || r.finished
	}
	l.runs = slices.DeleteFunc(l.runs, func(r *run) bool { return r.finished && len(r.Segments) == 0 })
	l.settleGaps()
	return changed
}

// publish writes the playlist. ended is whether it's complete.
func (l *loop) publish(ended bool) {
	// Runs overlap while one finishes, but the playlist only ever grows at
	// its end.
	var list []Run
	s := Status{ApplePlayable: true}
	for _, r := range l.runs {
		if len(r.Segments) == 0 {
			break
		}
		list = append(list, r.Run)
		s.Duration += r.Duration()
		s.Tracks = r.Tracks
		for _, seg := range r.Segments {
			s.Bytes += seg.Bytes
		}
		for _, t := range r.Tracks {
			s.ApplePlayable = s.ApplePlayable && ffmpeg.ApplePlays(t.Type, t.Codec)
		}
		if !r.finished {
			break
		}
	}
	if len(list) == 0 {
		return
	}
	l.c.setStatus(s)
	replace := fsutil.Replace
	if ended {
		replace = fsutil.ReplaceDurably // nobody will write it again
	}
	if err := replace(filepath.Join(l.job.Dir, LiveFile), livePlaylist(list, ended), fileMode); err != nil {
		l.Log.Error("the live playlist can't be written", "dir", l.job.Dir, "error", err)
		l.note(Internal, err)
	}
}

func (l *loop) save(r *run) {
	if err := r.save(); err != nil {
		l.Log.Error("a run's manifest can't be written", "dir", l.job.Dir, "run", r.Number, "error", err)
		l.note(Internal, err)
	}
}

// settleGaps works out what's missing before each run, once the one before
// it has ended, and tells about new parts.
func (l *loop) settleGaps() {
	for i, r := range l.runs {
		if r.Gap != nil || len(r.Segments) == 0 || i > 0 && !l.runs[i-1].finished {
			continue
		}
		gap := time.Duration(0) // before the first one, that's a late start
		if i > 0 {
			before := l.runs[i-1]
			gap = r.lead.gap
			// The source knows better than the clock, but only about what
			// it delivered: not if that didn't make it to the disk.
			if r.lead.unknown || r.Number != before.Number+1 || before.proc == nil || before.proc.Err() != nil {
				gap = max(0, r.StartedAt.Sub(before.end()))
			}
			if gap >= minGap {
				l.event(Gap, map[string]any{"seconds": int(gap.Seconds() + 0.5)})
			}
			if !SameFormat(before.Tracks, r.Tracks) {
				l.event(PartStarted, nil)
			}
		}
		s := gap.Seconds()
		r.Gap = &s
		l.save(r)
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
	l.update()
	for slices.ContainsFunc(l.runs, func(r *run) bool { return !r.finished }) {
		<-l.Clock.After(tick)
		l.update()
	}
	l.publish(!interrupted)
	res := Result{Status: l.c.Status(), Interrupted: interrupted, Err: l.lastErr}
	if !interrupted {
		l.judge(&res, stopped)
	}
	return res
}

// judge decides what became of the recording, from the media there is.
func (l *loop) judge(res *Result, stopped bool) {
	if len(l.runs) == 0 {
		res.Outcome = Failed
		reason := cmp.Or(l.reason, SourceUnavailable)
		if l.diskFull {
			reason = DiskFull
		} else if stopped {
			reason = StoppedByUser
		}
		res.Reasons = []Reason{reason}
		return
	}
	end, _ := l.c.target()
	late := max(0, l.runs[0].StartedAt.Sub(l.job.Start))
	gaps := time.Duration(0)
	for _, r := range l.runs {
		if r.Gap != nil {
			gaps += seconds(*r.Gap)
		}
	}
	if !stopped && !l.diskFull {
		gaps += max(0, end.Sub(l.runs[len(l.runs)-1].end()))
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
	if l.fatal {
		res.Reasons = append(res.Reasons, UnsupportedFormat)
	}
	res.Outcome = Completed
	if len(res.Reasons) > 0 {
		res.Outcome = Partial
	}
}

var _ Runner = (*ffmpeg.Tools)(nil)
