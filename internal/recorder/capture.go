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
	// A run this long shows that the stream works: the wait starts over even
	// if its media only shows up once it has ended.
	steady = 5 * time.Second
	// keyframeTime is how long a connection may go without a picture to
	// start with: it's scrambled, or there is no video where there should be.
	keyframeTime = 30 * time.Second
	// A stream with its own clock lags behind ours. Its end is waited for
	// this long, and a clock further off than that isn't believed.
	maxLag = 2 * time.Minute
	// folderRetry is how soon a folder that can't be used is tried again.
	folderRetry = 5 * time.Second
	// mountWait is how long a folder that was there before a restart may be
	// missing: a network disk may come later than the server, and what is
	// written before that would be hidden by it. After that, it's gone.
	mountWait = 5 * time.Minute
	// repairWait is how long the folder of a recording that only has to be
	// repaired may stay unusable: there may be media in it.
	repairWait = time.Hour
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
	left     *read            // what the last connection still had for us
	audio    bool             // the separate audio came too late for this run
	split    *mpegts.Splitter // of the connection, for MPEG-TS with separate audio
	cut      *cutting         // of the connection, for any other MPEG-TS
	cuts     int              // how many there were
	opened   time.Time        // when split or cut began
	retry    <-chan time.Time
	failures int

	dated  bool // the stream has a clock we believe
	judged bool // we know whether it has

	why   why       // it ended
	endAt time.Time // the end it had then

	started  bool
	told     map[string]bool // events that are sent once
	lastErr  error           // the last thing that went wrong,
	reason   Reason          // and what that means for a recording without media
	diskNext time.Time
}

// why is the reason a capture ends for good. The first one counts.
type why int

const (
	goesOn   why = iota
	timeOver     // by our clock, or by the stream's
	stopped      // by the user
	diskFull
	hopeless // trying again won't help
)

// end ends the capture for good. Whatever SetEnd and Stop say from now on
// comes too late; at is the end that was known.
func (l *loop) end(w why, at time.Time) {
	if l.why == goesOn {
		l.why, l.endAt = w, at
	}
}

// capture runs a job to its end.
func capture(ctx context.Context, r *Recorder, job Job, c *Capture) Result {
	l := &loop{Recorder: r, ctx: ctx, job: job, c: c, next: 1, told: map[string]bool{}}
	if job.Source != nil {
		defer job.Source.Close()
	}
	var before []Run
	for began := r.Clock.Now(); ; {
		var err error
		if job.Resumed && r.Clock.Now().Sub(began) < mountWait {
			_, err = os.Stat(job.Dir)
		}
		if err == nil {
			err = os.MkdirAll(filepath.Join(job.Dir, runsDir), dirMode)
		}
		if err == nil {
			before, err = Reconcile(job.Dir)
		}
		if err == nil {
			err = os.RemoveAll(filepath.Join(job.Dir, runsDir, cutDir)) // left by a crash
		}
		if err == nil {
			break
		}
		if l.complete() && (job.Source != nil || r.Clock.Now().Sub(began) >= repairWait) {
			return Result{Outcome: Failed, Reasons: []Reason{Internal}, End: l.endAt, Err: err}
		}
		// The disk may be back in time.
		r.Log.Error("the recording's folder can't be used yet", "dir", job.Dir, "err", err)
		select {
		case <-ctx.Done():
			return Result{Interrupted: true, Err: err}
		case <-r.Clock.After(folderRetry):
		}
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
			if err := l.stageA(); err != nil {
				l.broken(Internal, err)
				break
			}
			l.startRun()
			if (l.split != nil || l.cut != nil) && l.cur == nil && l.Clock.Now().Sub(l.opened) >= keyframeTime {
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
	if l.why != goesOn {
		return true
	}
	end, stop := l.c.target()
	last := end
	if l.dated {
		last = end.Add(maxLag)
	}
	switch {
	case stop:
		l.end(stopped, end)
	case !l.Clock.Now().Before(last):
		l.end(timeOver, end)
	}
	return l.why != goesOn
}

// A feed reads one connection of the source.
type feed struct {
	left   *read // couldn't be handed over; once exited is closed
	chunks chan read
	cancel context.CancelFunc
	exited chan struct{}
}

type read struct {
	source.Chunk
	info source.Info
	at   time.Time // when it came
	err  error     // the last one
}

func (l *loop) connect() {
	ctx, cancel := context.WithCancel(l.ctx)
	f := &feed{l.left, make(chan read), cancel, make(chan struct{})}
	src, clk := l.job.Source, l.Clock
	l.left = nil
	l.feed = f
	l.judged = false // it may be another server
	go func() {
		defer close(f.exited)
		for {
			if f.left == nil {
				c, err := src.Next(ctx)
				f.left = &read{c, src.Info(), clk.Now(), err}
			}
			got := *f.left
			select {
			case f.chunks <- got:
				f.left = nil
			case <-ctx.Done():
				return
			}
			if got.err != nil {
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
	// The source goes on after this one, so it would be lost. With separate
	// audio it's of no use, since the rest of the audio is gone. MPEG-TS
	// goes on with whatever is live then.
	if c := l.feed.left; c != nil && c.err == nil && c.info.HLS && !c.info.SeparateAudio {
		l.left = c
	}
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
	if l.cur != nil {
		l.cur.steady = l.Clock.Now().Sub(l.cur.since) >= steady
	}
	// If media came but can't be recorded, that says more than the error.
	l.endStream()
	l.c.setPhase(Interrupted)
	if errors.Is(err, source.ErrUnsupported) {
		l.note(reason, err)
		end, _ := l.c.target()
		l.end(hopeless, end)
		return
	}
	wait := min(firstWait<<min(l.failures, 10), maxWait)
	l.failures++
	l.Log.Warn("the recording is interrupted", "dir", l.job.Dir, "error", err, "retry_in", wait)
	// If the source broke, it knows what it missed. If we did, it doesn't.
	l.lead.unknown = l.lead.unknown || reason != SourceUnavailable
	l.lead.again = cmp.Or(l.lead.again, err)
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
			if c.Track == source.Main {
				l.end(timeOver, end)
			}
			return nil
		}
	}
	if c.Track == source.Audio {
		if l.cur == nil {
			return nil
		}
		l.audio = l.audio || l.cur.deaf()
		return l.cur.add(source.Audio, c.Init, c.Data)
	}
	if l.recorded(c) {
		return nil
	}
	if c.Boundary || l.audio {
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
	} else if c.info.SeparateAudio {
		// Until ffmpeg reads HLS itself (step 4 of the ffmpeg-first plan):
		// pieces would start at zero, and the audio wouldn't fit them.
		if l.split == nil {
			l.split, l.opened = &mpegts.Splitter{}, l.Clock.Now()
		}
		err = l.parts(c, l.split.Push(c.Data))
	} else {
		err = l.cutChunk(c)
	}
	if err == nil {
		l.startRun()
	}
	return err
}

// recorded reports whether we had c before a restart: a new connection starts
// behind the live edge. Only date-times can tell.
func (l *loop) recorded(c read) bool {
	if l.cur != nil || len(l.runs) == 0 || !l.dated || c.Time.IsZero() {
		return false
	}
	last := l.runs[len(l.runs)-1]
	return last.proc == nil && last.Dated && c.Time.Add(c.Duration/2).Before(last.end())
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
	l.begin(c, min(offset, c.Duration), programme)
}

// begin begins a run with media that starts at an offset in c: a segment
// comes once it's over.
func (l *loop) begin(c read, offset time.Duration, programme []int) {
	dated := l.dated && !c.Time.IsZero()
	start := c.at.Add(offset - c.Duration - c.Behind)
	if dated {
		start = c.Time.Add(offset)
	}
	l.cur = &run{
		Run: Run{
			Number:   l.next,
			Dir:      filepath.Join(l.job.Dir, runsDir, runName(l.next)),
			Manifest: Manifest{Version: 1, StartedAt: start, Dated: dated},
		},
		lead: l.lead, since: l.Clock.Now(), info: c.info, programme: programme,
	}
	l.lead, l.audio = lead{}, false
	l.next++
}

// startRun starts ffmpeg once it's clear what there is to record.
func (l *loop) startRun() {
	if l.cur == nil || l.cur.proc != nil || !l.cur.ready(l.Clock.Now(), l.formats()) {
		return
	}
	if err := l.launch(); err != nil {
		l.broken(Internal, err)
	} else if l.split != nil {
		l.cur.settle(l.split)
	}
}

// formats is what tells the current run whether its tracks have shown their
// format: nil for fMP4.
func (l *loop) formats() formats {
	switch {
	case l.split != nil:
		return l.split
	case l.cut != nil:
		return l.cut
	}
	return nil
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
	l.c.setPhase(Capturing)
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
	for _, s := range slices.Concat(r.left, r.skipped) {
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
	l.endCut()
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
		if more && (r == l.cur || r.steady) {
			l.failures = 0
		}
		if r.finished && r != l.cur {
			if err := r.proc.Err(); err != nil {
				l.Log.Warn("a run didn't end cleanly", "dir", l.job.Dir, "run", r.Number, "error", err)
			}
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
		s.Bytes += r.Bytes()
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
		if err := r.save(); err != nil { // it can be worked out again
			l.Log.Error("a run's manifest can't be written", "dir", l.job.Dir, "run", r.Number, "error", err)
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
		end, _ := l.c.target()
		l.end(diskFull, end)
	}
}

// finish ends the capture: ffmpeg has about 15 s to write what it has.
func (l *loop) finish() Result {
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
	res := Result{Status: l.c.Status(), Interrupted: interrupted, End: l.endAt, Err: l.lastErr}
	if !interrupted {
		l.judge(&res)
	}
	return res
}

// judge decides what became of the recording, from the media there is.
func (l *loop) judge(res *Result) {
	end := l.endAt
	var early Reason // it ended before its end
	switch l.why {
	case stopped:
		early = StoppedByUser
	case diskFull:
		early = DiskFull
	}
	if len(l.runs) == 0 {
		res.Outcome, res.Reasons = Failed, []Reason{cmp.Or(early, l.reason, SourceUnavailable)}
		return
	}
	late := max(0, l.runs[0].StartedAt.Sub(l.job.Start))
	gaps := time.Duration(0)
	for _, r := range l.runs {
		if r.Gap != nil { // only what's inside the window
			from, to := r.StartedAt.Add(-seconds(*r.Gap)), r.StartedAt
			if from.Before(l.job.Start) {
				from = l.job.Start
			}
			if to.After(end) {
				to = end
			}
			gaps += max(0, to.Sub(from))
		}
	}
	if early == "" {
		gaps += max(0, end.Sub(l.runs[len(l.runs)-1].end()))
	}
	res.Missing = late + gaps
	if early != "" {
		res.Reasons = append(res.Reasons, early)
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
	res.Outcome = Completed
	if len(res.Reasons) > 0 {
		res.Outcome = Partial
	}
}

var _ Runner = (*ffmpeg.Tools)(nil)
