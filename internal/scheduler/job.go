package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"slices"
	"time"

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
)

// job is the work on one recording, from its start until there's nothing
// left to do. Only Scheduler.pass starts one, and only once while the server
// runs.
type job struct {
	cancel  context.CancelFunc
	done    chan struct{}
	capture capture // nil if it was over before; Scheduler.mu guards it
}

// begin starts to work on a recording: the capture if its time isn't over,
// else whatever there's left to do after a restart.
func (s *Scheduler) begin(ctx context.Context, r *Recording) *job {
	ctx, cancel := context.WithCancel(ctx)
	j := &job{cancel: cancel, done: make(chan struct{})}
	rec := *r
	over := !r.occupies(s.Clock.Now())
	var events chan recorder.Event
	if !over {
		j.capture, events = s.start(ctx, &rec, r.EffectiveEnd, s.open(&rec))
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
			done, again := s.watch(ctx, &rec, j.capture, events)
			for again { // its end was moved at the last moment
				var c capture
				c, events = s.start(ctx, &rec, rec.EffectiveEnd, s.open(&rec))
				s.mu.Lock()
				j.capture = c
				s.mu.Unlock()
				s.poke() // the end may have moved once more
				done, again = s.watch(ctx, &rec, c, events)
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

func (s *Scheduler) start(ctx context.Context, r *Recording, end time.Time, src source.Source) (capture, chan recorder.Event) {
	events, id := make(chan recorder.Event, 256), r.ID // r changes meanwhile
	return s.capture(ctx, recorder.Job{Dir: s.folder(r), Start: r.EffectiveStart, End: end, Resumed: r.PlaybackAvailable(), Source: src, Event: func(e recorder.Event) {
		select {
		case events <- e:
		default:
			s.Log.Warn("an event is lost: the database is too slow", "recording", id, "kind", e.Kind)
		}
	}}), events
}

// watch stores what a capture does, until it ends. done means that its files
// can be made, again that it has to go on: it ended before it heard of a
// later end. If it's neither, there's nothing more to do for now.
func (s *Scheduler) watch(ctx context.Context, r *Recording, c capture, events chan recorder.Event) (done, again bool) {
	timer := s.Clock.After(s.statusEvery)
	for {
		var batch []recorder.Event
		over := false
		select {
		case e := <-events:
			batch = append(batch, e)
		case <-timer:
			timer = s.Clock.After(s.statusEvery)
		case <-c.Done():
			over = true
		}
		for len(events) > 0 {
			batch = append(batch, <-events)
		}
		status := c.Status()
		var res recorder.Result
		if over {
			res = c.Result()
			status = res.Status
		}
		ok := s.update(ctx, r, func(ctx context.Context, tx *sql.Tx, now time.Time) error {
			for _, e := range batch {
				if err := addEvent(ctx, tx, r.ID, e.At, e.Kind, e.Detail); err != nil {
					return err
				}
			}
			r.progress(status)
			again = false
			if !over || res.Interrupted {
				return nil
			}
			if r.StoppedAt.IsZero() && r.EffectiveEnd.After(res.End) && now.Before(r.EffectiveEnd) {
				again = true
				return nil
			}
			return s.captured(ctx, tx, r, res, now)
		})
		if over || !ok {
			if ok && !again && r.Status != StatusFinalizing && !res.Interrupted {
				s.removeEmpty(r)
			}
			return ok && r.Status == StatusFinalizing, ok && again
		}
	}
}

// progress takes over what there is so far.
func (r *Recording) progress(s recorder.Status) {
	if s.Tracks == nil {
		return
	}
	r.ApplePlayable = s.ApplePlayable
	r.Duration, r.Bytes, r.Tracks = s.Duration, s.Bytes, s.Tracks
}

// captured stores how a capture ended.
func (s *Scheduler) captured(ctx context.Context, tx *sql.Tx, r *Recording, res recorder.Result, now time.Time) error {
	stopped := !r.StoppedAt.IsZero()
	if res.Outcome == recorder.Failed {
		if stopped {
			r.Status, r.Open, r.FinishedAt = StatusCancelled, false, now
			return addEvent(ctx, tx, r.ID, now, EventCancelled, nil)
		}
		detail := map[string]any{}
		if res.Err != nil {
			detail["error"] = res.Err.Error()
		}
		return s.fail(ctx, tx, r, now, res.Reasons[0], detail)
	}
	reasons := slices.Clone(res.Reasons)
	if i := slices.Index(reasons, recorder.LateStart); i >= 0 && r.Waiting {
		reasons[i] = Conflict
	}
	if stopped && !slices.Contains(reasons, recorder.StoppedByUser) {
		reasons = append(reasons, recorder.StoppedByUser)
	}
	// After a restart the runs are judged again, but they don't tell
	// everything: why it ended, for one.
	if r.Outcome != recorder.Partial {
		r.Outcome, r.Reasons = recorder.Completed, reasons
		if len(reasons) > 0 {
			r.Outcome = recorder.Partial
		}
	}
	r.Status = StatusFinalizing
	return nil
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
	if len(r.Parts) > 0 {
		return true
	}
	if info, ok, _ := finalize.Load(s.folder(r)); ok {
		if r.Outcome != "" {
			return true
		}
		// The database is an older copy: the files know more.
		return s.update(ctx, r, func(context.Context, *sql.Tx, time.Time) error {
			r.Status, r.Outcome, r.Reasons = StatusFinalizing, info.Outcome, info.Reasons
			return nil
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
	c, events := s.start(ctx, r, end, nil)
	if r.Status == StatusRecording {
		done, _ := s.watch(ctx, r, c, events) // its time is over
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
	return s.update(ctx, r, func(ctx context.Context, tx *sql.Tx, now time.Time) error {
		r.progress(res.Status)
		if r.Status != StatusFinalizing {
			return nil // it has its status; only the files are missing
		}
		return s.captured(ctx, tx, r, res, now)
	})
}

// lost gives up on a recording whose media is gone.
func (s *Scheduler) lost(ctx context.Context, r *Recording, why string) {
	s.update(ctx, r, func(ctx context.Context, tx *sql.Tx, now time.Time) error {
		return s.fail(ctx, tx, r, now, recorder.Internal, map[string]any{"error": why})
	})
}

// finish makes the recording's files and cleans up.
func (s *Scheduler) finish(ctx context.Context, r *Recording) {
	dir := s.folder(r)
	if len(r.Parts) == 0 {
		info, err := s.Finalize.Run(ctx, finalize.Job{Dir: dir, Info: r.info(), Pending: func(err error) {
			reason := "error"
			if errors.Is(err, finalize.ErrNoSpace) {
				reason = "no_space"
			}
			// It can be played as it is.
			s.update(ctx, r, func(ctx context.Context, tx *sql.Tx, now time.Time) error {
				if err := r.settle(ctx, tx, now); err != nil {
					return err
				}
				return addEvent(ctx, tx, r.ID, now, EventMP4Pending, map[string]any{"reason": reason})
			})
		}})
		if errors.Is(err, finalize.ErrNoMedia) {
			s.lost(ctx, r, "the recording's media is missing")
			return
		}
		if err != nil {
			return // interrupted
		}
		if !s.update(ctx, r, func(ctx context.Context, tx *sql.Tx, now time.Time) error {
			r.Parts, r.Duration, r.Bytes = info.Parts, info.Duration(), info.Bytes()
			return r.settle(ctx, tx, now)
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
	s.update(ctx, r, func(context.Context, *sql.Tx, time.Time) error { r.Open = false; return nil })
}

// settle gives a recording its final status.
func (r *Recording) settle(ctx context.Context, tx *sql.Tx, now time.Time) error {
	if r.Status != StatusFinalizing {
		return nil
	}
	r.Status, r.FinishedAt = Status(r.Outcome), now
	var detail map[string]any
	if len(r.Reasons) > 0 {
		detail = map[string]any{"reasons": r.Reasons}
	}
	return addEvent(ctx, tx, r.ID, now, EventFinished, detail)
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

// update changes a recording in the database and in r. f gets it as it is
// now. If the database can't be written, it's tried again: what a capture
// came to mustn't get lost. It returns false if the recording is gone, or
// if ctx ended first; the first try is made even then.
func (s *Scheduler) update(ctx context.Context, r *Recording, f func(ctx context.Context, tx *sql.Tx, now time.Time) error) bool {
	write := context.WithoutCancel(ctx)
	for {
		now := s.Clock.Now()
		err := s.tx(write, func(tx *sql.Tx) error {
			fresh, err := load(write, tx, r.ID)
			if err != nil {
				return err
			}
			*r = *fresh
			if err := f(write, tx, now); err != nil {
				return err
			}
			return save(write, tx, r, now)
		})
		if err == nil {
			return true
		}
		if errors.Is(err, ErrNotFound) {
			return false
		}
		s.Log.Error("a recording can't be stored", "recording", r.ID, "err", err)
		select {
		case <-ctx.Done():
			return false
		case <-s.Clock.After(storeRetry):
		}
	}
}
