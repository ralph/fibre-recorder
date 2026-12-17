package scheduler

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"slices"
	"time"

	"fibre-recorder/internal/events"
	"fibre-recorder/internal/finalize"
	"fibre-recorder/internal/recorder"
	"fibre-recorder/internal/source"
)

const (
	storeRetry = 10 * time.Second
	// missingFolder is how long a recording's folder may be missing after a
	// start before the recording is lost: a network disk may take a while.
	missingFolder = time.Hour
	watchedEvery  = time.Minute
	// eraseEvery is how soon files that can't be deleted are tried again. It
	// doubles each time, up to eraseMax.
	eraseEvery = 30 * time.Second
	eraseMax   = time.Hour
)

// job is the work on one recording, from its start until there's nothing
// left to do. Scheduler.pass starts it, once while the server runs. Only if
// the recording is deleted, another one takes over.
type job struct {
	cancel  context.CancelFunc
	done    chan struct{}
	capture capture // nil if it was over before; Scheduler.mu guards it

	erasing bool // it deletes the recording
	wait    time.Duration
	// Valid once done is closed:
	err  error // why it couldn't be deleted
	next time.Time
}

// liveCapture is a capture with what belongs to it.
type liveCapture struct {
	capture
	events chan recorder.Event
	cancel context.CancelFunc
}

func (j *job) over() bool { return closed(j.done) }

func closed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// begin starts to work on a recording: the capture if its time is on, else
// whatever there's left to do after a restart.
func (s *Scheduler) begin(ctx context.Context, r *Recording) *job {
	ctx, cancel := context.WithCancel(ctx)
	j := &job{cancel: cancel, done: make(chan struct{})}
	rec := *r
	over := r.State != StateRecording
	var c liveCapture
	if !over {
		c = s.start(ctx, &rec, r.EffectiveEnd, s.open(&rec))
		j.capture = c
	}
	go func() {
		defer close(j.done)
		defer cancel()
		defer s.poke() // there's room for others
		if over {
			if !s.resume(ctx, &rec) {
				return
			}
		} else {
			done, again := s.watch(ctx, &rec, c)
			for again { // its end was moved at the last moment
				c = s.start(ctx, &rec, rec.EffectiveEnd, s.open(&rec))
				s.mu.Lock()
				j.capture = c
				s.mu.Unlock()
				s.poke() // the end may have moved once more
				done, again = s.watch(ctx, &rec, c)
			}
			if !done {
				return
			}
		}
		s.poke()
		s.finish(ctx, &rec)
	}()
	return j
}

// open returns a channel's stream.
func (s *Scheduler) open(r *Recording) source.Source {
	id, playlist, channel := r.ID, r.playlist, r.ChannelID // r changes meanwhile
	return source.New(source.Options{
		Fetch:     s.Fetch,
		Clock:     s.Clock,
		MaxHeight: s.Config().Sources.MaxHeight,
		Resolve: func(ctx context.Context, failed bool) (source.Target, error) {
			if failed {
				if err := s.Library.ReloadPlaylist(ctx, playlist); err != nil {
					s.Log.Warn("the playlist can't be loaded again", "recording", id, "err", err)
				}
			}
			stream, err := s.Library.StreamFor(ctx, channel)
			return source.Target{URL: stream.URL, Header: stream.Header()}, err
		},
	})
}

func (s *Scheduler) start(ctx context.Context, r *Recording, end time.Time, src source.Source) liveCapture {
	ctx, cancel := context.WithCancel(ctx)
	events, id := make(chan recorder.Event, 256), r.ID // r changes meanwhile
	c := s.capture(ctx, recorder.Job{Dir: s.folder(r), Start: r.EffectiveStart, End: end, Resumed: r.PlaybackAvailable(), Source: src, Event: func(e recorder.Event) {
		select {
		case events <- e:
		default:
			s.Log.Warn("an event is lost: the disk is too slow", "recording", id, "kind", e.Kind)
		}
	}})
	return liveCapture{c, events, cancel}
}

// watch stores what a capture does, until it ends. done means that its files
// can be made, again that it has to go on: it ended before it heard of a
// later end. If it's neither, there's nothing more to do for now. Either way
// the capture is over: it doesn't write any more, nor has it a connection.
func (s *Scheduler) watch(ctx context.Context, r *Recording, c liveCapture) (done, again bool) {
	timer := s.Clock.After(s.statusEvery)
	for {
		var batch []recorder.Event
		over := false
		select {
		case e := <-c.events:
			batch = append(batch, e)
		case <-timer:
			timer = s.Clock.After(s.statusEvery)
		case <-c.Done():
			over = true
		}
		for len(c.events) > 0 {
			batch = append(batch, <-c.events)
		}
		status := c.Status()
		var res recorder.Result
		if over {
			res = c.Result()
			status = res.Status
		} else if len(batch) == 0 && !r.newMedia(status) {
			continue // nothing to store
		}
		ok := s.update(ctx, r, func(u *unit, r *Recording) error {
			for _, e := range batch {
				if err := u.emit(r, noted{e.At, e.Kind, e.Detail}); err != nil {
					return err
				}
			}
			if err := r.progress(u, status); err != nil {
				return err
			}
			again = false
			if !over || res.Interrupted {
				return nil
			}
			if r.State == StateRecording && r.EffectiveEnd.After(res.End) && u.now.Before(r.EffectiveEnd) {
				again = true
				return nil
			}
			return s.captured(u, r, res)
		})
		if !ok {
			c.cancel()
			<-c.Done()
		}
		if over || !ok {
			if ok && r.State == StateDone {
				s.removeEmpty(r)
			}
			return ok && r.State == StateJoining, ok && again
		}
	}
}

// progress takes over the tracks there are so far, if they changed. How long
// it is, and how big, isn't stored until it's over.
func (r *Recording) progress(u *unit, s recorder.Status) error {
	if !r.newMedia(s) {
		return nil
	}
	return u.emit(r, media{s.Tracks, s.ApplePlayable})
}

// newMedia reports whether a capture has other tracks than a recording
// knows of.
func (r *Recording) newMedia(s recorder.Status) bool {
	return s.Tracks != nil && (!slices.Equal(s.Tracks, r.Tracks) || s.ApplePlayable != r.ApplePlayable)
}

// captured stores how a capture ended.
func (s *Scheduler) captured(u *unit, r *Recording, res recorder.Result) error {
	stopped := !r.StoppedAt.IsZero()
	if res.Outcome == recorder.Failed {
		if stopped {
			return u.emit(r, cancelled{})
		}
		why := ""
		if res.Err != nil {
			why = res.Err.Error()
		}
		return s.fail(u, r, res.Reasons[0], why)
	}
	reasons := slices.Clone(res.Reasons)
	if i := slices.Index(reasons, recorder.LateStart); i >= 0 && r.Waited {
		reasons[i] = Conflict
	}
	if stopped && !slices.Contains(reasons, recorder.StoppedByUser) {
		reasons = append(reasons, recorder.StoppedByUser)
	}
	// The end was moved just after the capture had ended, and now it's too
	// late to go on.
	if late := r.EffectiveEnd.Sub(res.End); !stopped && late > 0 && res.Missing+late > s.Config().Recording.GapTolerance.Duration && !slices.Contains(reasons, recorder.Gaps) {
		reasons = append(reasons, recorder.Gaps)
	}
	r.live(res.Status)
	e := capturedFrom(r, r.Outcome, r.Reasons)
	// After a restart the runs are judged again, but they don't tell
	// everything: why it ended, for one.
	if r.Outcome != recorder.Partial {
		e.Outcome, e.Reasons = recorder.Completed, reasons
		if len(reasons) > 0 {
			e.Outcome = recorder.Partial
		}
	}
	return u.emit(r, e)
}

// removeEmpty deletes the folder of a recording without media.
func (s *Scheduler) removeEmpty(r *Recording) {
	if runs, err := recorder.LoadRuns(s.folder(r)); err != nil || len(runs) > 0 {
		return
	}
	if err := s.removeFolder(r); err != nil {
		s.Log.Warn("an empty recording's folder can't be removed", "recording", r.ID, "err", err)
	}
}

// resume goes on with a recording whose capture was over before the server
// started. What a power cut has done to the runs is repaired first.
func (s *Scheduler) resume(ctx context.Context, r *Recording) bool {
	if r.State == StateTidying {
		return true
	}
	if info, ok, _ := finalize.Load(s.folder(r)); ok {
		if r.Outcome != "" {
			return true
		}
		// The stream is an older copy: the files know more.
		return s.update(ctx, r, func(u *unit, r *Recording) error {
			if len(r.Tracks) == 0 { // the stream may be older than the media, too
				r.Tracks, r.ApplePlayable = info.Tracks()
			}
			return u.emit(r, capturedFrom(r, info.Outcome, info.Reasons))
		})
	}
	if r.PlaybackAvailable() { // there was media, so there has to be a folder
		for until := s.Clock.Now().Add(missingFolder); ; {
			_, err := os.Stat(s.folder(r))
			if err == nil {
				break
			}
			s.Log.Error("a recording's folder is missing", "recording", r.ID, "err", err)
			if errors.Is(err, fs.ErrNotExist) && !s.Clock.Now().Before(until) {
				s.lost(ctx, r, "the recording's folder is missing")
				return false
			}
			select {
			case <-ctx.Done():
				return false
			case <-s.Clock.After(time.Minute):
			}
		}
	}
	end := earlier(r.EffectiveEnd, s.Clock.Now())
	if !r.StoppedAt.IsZero() {
		end = earlier(end, r.StoppedAt)
	}
	c := s.start(ctx, r, end, nil)
	if r.State == StateEnding {
		done, _ := s.watch(ctx, r, c)
		return done
	}
	<-c.Done()
	res := c.Result()
	if res.Interrupted {
		return false
	}
	if res.Outcome == recorder.Failed {
		s.lost(ctx, r, "the recording's media is missing")
		return false
	}
	return s.update(ctx, r, func(u *unit, r *Recording) error {
		if r.State == StatePending {
			return r.progress(u, res.Status) // it has its outcome; only the files are missing
		}
		return s.captured(u, r, res)
	})
}

// lost gives up on a recording whose media is gone.
func (s *Scheduler) lost(ctx context.Context, r *Recording, why string) {
	s.update(ctx, r, func(u *unit, r *Recording) error { return s.fail(u, r, recorder.Internal, why) })
}

// finish makes the recording's files and cleans up.
func (s *Scheduler) finish(ctx context.Context, r *Recording) {
	dir := s.folder(r)
	if r.State != StateTidying {
		info, err := s.Finalize.Run(ctx, finalize.Job{Dir: dir, Info: r.info(), Pending: func(err error) {
			reason := "error"
			if errors.Is(err, finalize.ErrNoSpace) {
				reason = "no_space"
			}
			// It can be played as it is.
			s.update(ctx, r, func(u *unit, r *Recording) error { return r.settle(u, deferred{reason}) })
		}})
		if errors.Is(err, finalize.ErrNoMedia) {
			s.lost(ctx, r, "the recording's media is missing")
			return
		}
		if err != nil {
			return // interrupted
		}
		if !s.update(ctx, r, func(u *unit, r *Recording) error {
			return r.settle(u, made{info.Parts, info.Duration(), info.Bytes()})
		}) {
			return
		}
	}
	// The recording is done. What fails now is tried again after a restart.
	failed := false
	if err := s.Finalize.Thumbnail(ctx, dir); err != nil {
		if ctx.Err() != nil {
			return
		}
		failed = true
		s.Log.Warn("a recording's thumbnail can't be made", "recording", r.ID, "err", err)
	}
	// Whoever began to watch before the files were there still does. That can
	// take until their session ends.
	for s.Viewers.Watched(r.ID) {
		select {
		case <-ctx.Done():
			return
		case <-s.Clock.After(watchedEvery):
		}
	}
	if err := finalize.RemoveRuns(dir); err != nil {
		failed = true
		s.Log.Warn("a recording's runs can't be removed", "recording", r.ID, "err", err)
	}
	if failed {
		return
	}
	s.update(ctx, r, func(u *unit, r *Recording) error { return u.emit(r, tidied{}) })
}

// settle takes a step out of StateJoining: from now on, the recording shows
// its outcome.
func (r *Recording) settle(u *unit, next stepper) error {
	if r.State == StateJoining {
		if err := u.emit(r, finished{r.Reasons}); err != nil {
			return err
		}
	}
	return u.emit(r, next)
}

// erase has a recording's files deleted, and then the recording. The job
// takes over from the one there is, and tries once; pass starts the next one
// after wait. s.mu is held.
func (s *Scheduler) erase(r *Recording, wait time.Duration) *job {
	before := s.jobs[r.ID]
	if before != nil && before.erasing && !before.over() {
		return before
	}
	j := &job{cancel: func() {}, done: make(chan struct{}), erasing: true, wait: wait}
	if before != nil {
		j.capture = before.capture // it still has its connection
		before.cancel()
	}
	s.jobs[r.ID] = j
	rec := *r
	go func() {
		defer close(j.done)
		s.Viewers.End(rec.ID) // an open file can keep a network folder from being deleted
		if before != nil {
			<-before.done
		}
		if j.err = s.remove(&rec); j.err != nil {
			j.next = s.Clock.Now().Add(j.wait)
			s.poke()
			s.Log.Error("a recording can't be deleted yet", "recording", rec.ID, "err", j.err)
			return
		}
		s.Log.Info("a recording is deleted", "recording", rec.ID)
		s.poke()
	}()
	return j
}

func (s *Scheduler) remove(r *Recording) error {
	if r.Dir != "" {
		if err := s.removeFolder(r); err != nil {
			return err
		}
	}
	ctx := context.Background() // the files are gone
	err := s.write(ctx, byRecorder, func(u *unit) error {
		r, err := u.get(r.ID)
		if err != nil || r.State != StateDeleting {
			return err
		}
		return u.emit(r, deleted{})
	})
	if errors.Is(err, ErrNotFound) {
		err = nil
	}
	if err == nil {
		s.purgeLater(ctx)
	}
	return err
}

// info describes the recording for its folder.
func (r *Recording) info() finalize.Info {
	i := finalize.Info{ID: r.ID, Title: r.Title, Channel: r.ChannelName, Start: r.EffectiveStart, End: r.EffectiveEnd,
		Outcome: r.Outcome, Reasons: r.Reasons}
	if r.Programme != nil {
		i.Programme = &r.Programme.Programme
	}
	return i
}

// update changes a recording, on the stream and in r. f gets it as it is
// now. If the stream can't be written, it's tried again: what a capture
// came to mustn't get lost. It returns false if the recording is gone or is
// being deleted, or if ctx ended first; the first try is made even then.
func (s *Scheduler) update(ctx context.Context, r *Recording, f func(u *unit, r *Recording) error) bool {
	write := context.WithoutCancel(ctx)
	unsure := false
	for {
		var now *Recording
		err := s.write(write, byRecorder, func(u *unit) error {
			fresh, err := u.get(r.ID)
			if err != nil {
				return err
			}
			if fresh.State == StateDeleting {
				return ErrNotFound
			}
			now = fresh
			return f(u, fresh)
		})
		if err == nil {
			*r = *now // only what is written
			return true
		}
		if errors.Is(err, ErrNotFound) {
			return false
		}
		if errors.Is(err, ErrState) && unsure {
			// The try before was written after all: what it decided is
			// past now.
			if now := s.proj.get(r.ID); now != nil {
				*r = *now
				return true
			}
			return false
		}
		unsure = unsure || errors.Is(err, events.ErrUnsure)
		s.Log.Error("a recording can't be stored", "recording", r.ID, "err", err)
		if errors.Is(err, ErrState) {
			return false // trying again won't help
		}
		select {
		case <-ctx.Done():
			return false
		case <-s.Clock.After(storeRetry):
		}
	}
}
