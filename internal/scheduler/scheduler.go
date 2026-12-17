// Package scheduler keeps the recordings: it books them, starts and ends them
// in time, has them finalized, and goes on after a restart (spec §5, §6).
//
// The event stream is the only truth (decision 46). Bookings add to it and
// wake up Run, which compares the recordings with what is going on and does
// what is due. A restart is nothing special: nothing is going on yet.
package scheduler

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/config"
	"fibre-recorder/internal/events"
	"fibre-recorder/internal/finalize"
	"fibre-recorder/internal/library"
	"fibre-recorder/internal/playback"
	"fibre-recorder/internal/recorder"
	"fibre-recorder/internal/source"
)

// lookEvery is how often Run looks at everything, if nothing is due before:
// the guide may have changed, or the clock. It only reads then, so that the
// disks can sleep.
const lookEvery = 30 * time.Second

// passRetry is how soon Run tries again after an error, like a disk that is
// full: a recording may be about to start.
const passRetry = 2 * time.Second

// Options configures New. All are required.
type Options struct {
	DB      *sql.DB // the library's and the people's
	Events  *events.Log
	Clock   clock.Clock
	Log     *slog.Logger
	Config  func() *config.Config
	Library *library.Library
	Fetch   source.Fetcher // for the streams
	// Proxy is how ffmpeg reads HLS streams: the proxy of Fetch.
	Proxy  recorder.Granter
	Runner recorder.Runner
	// Free is how much space is left where path is: fsutil.Free.
	Free     func(path string) (int64, error)
	Finalize Finalizer
	Viewers  *playback.Sessions
}

// Scheduler is the recordings.
type Scheduler struct {
	Options
	wake chan struct{}

	proj     *projection
	follower *events.Follower
	writing  sync.Mutex // one unit at a time
	// unsure is set when a unit's commits may or may not be written: the
	// next one first waits until the projection has what the stream has.
	// writing guards it.
	unsure bool
	// purging is set while deleted recordings' events are being purged,
	// which purges waits for.
	purging atomic.Bool
	purges  sync.WaitGroup

	mu   sync.Mutex
	jobs map[string]*job // by recording

	// guide is the library's GuideChanges that every recording has followed.
	// Only pass uses it.
	guide    uint64
	followed bool // false until the first pass, and after an error

	// For tests.
	capture     func(ctx context.Context, j recorder.Job) capture
	statusEvery time.Duration // how often a capture's progress is looked at
	append      func(ctx context.Context, last uint64, c events.Commit) (uint64, error)
}

// capture is a *recorder.Capture.
type capture interface {
	SetEnd(time.Time)
	Stop()
	Status() recorder.Status
	Done() <-chan struct{}
	Result() recorder.Result
}

// Finalizer is a *finalize.Finalizer.
type Finalizer interface {
	Run(ctx context.Context, j finalize.Job) (finalize.Info, error)
	Thumbnail(ctx context.Context, dir string) error
}

// New returns a Scheduler, once it has read the recordings' events. It keeps
// up with the stream until ctx ends, which must be after Run has returned:
// jobs write as they stop. Run does the work.
func New(ctx context.Context, o Options) (*Scheduler, error) {
	s := &Scheduler{Options: o, wake: make(chan struct{}, 1), jobs: map[string]*job{}, statusEvery: 5 * time.Second,
		proj: newProjection(), append: o.Events.Append}
	s.capture = func(ctx context.Context, j recorder.Job) capture {
		r := o.Config().Recording
		rec := &recorder.Recorder{Runner: o.Runner, Clock: o.Clock, Log: o.Log, Free: o.Free,
			Reserve: int64(r.DiskReserve), Tolerance: r.GapTolerance.Duration, Proxy: o.Proxy}
		return rec.Start(ctx, j)
	}
	var err error
	if s.follower, err = o.Events.Follow(ctx, s.proj.apply); err != nil {
		return nil, fmt.Errorf("the recordings can't be read: %w", err)
	}
	return s, nil
}

// Sync returns once the recordings have every event that is on the stream
// now: also what others wrote.
func (s *Scheduler) Sync(ctx context.Context) error {
	last, err := s.Events.Last(ctx)
	if err != nil {
		return err
	}
	return s.follower.Wait(ctx, last)
}

// Run records until ctx ends. It returns once everything has stopped, at
// most about 15 s later; what was interrupted goes on the next time.
func (s *Scheduler) Run(ctx context.Context) {
	for ctx.Err() == nil {
		next, err := s.pass(ctx)
		if err != nil {
			if ctx.Err() == nil {
				s.Log.Error("the recordings can't be looked after", "err", err)
			}
			next = s.Clock.Now().Add(passRetry)
		}
		select {
		case <-ctx.Done():
		case <-s.wake:
		case <-s.Clock.After(next.Sub(s.Clock.Now())):
		}
	}
	s.mu.Lock()
	jobs := slices.Collect(maps.Values(s.jobs))
	s.mu.Unlock()
	for _, j := range jobs {
		<-j.done
	}
	s.purges.Wait()
}

// poke wakes Run up.
func (s *Scheduler) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// pass does everything that's due and returns when there's more to do.
func (s *Scheduler) pass(ctx context.Context) (time.Time, error) {
	s.purgeLater(ctx) // also when nothing else can be written: it frees room
	open, now, err := s.decide(ctx)
	if err != nil {
		return now.Add(lookEvery), err
	}
	return s.act(ctx, open, now), nil
}

// decide is the part of a pass that writes: it follows the guide, plans, and
// starts what is due. It returns the recordings that aren't done, as they
// are now.
func (s *Scheduler) decide(ctx context.Context) (open []*Recording, now time.Time, err error) {
	now = s.now()
	guide := s.Library.GuideChanges()
	moved := !s.followed || guide != s.guide
	s.followed = true
	err = s.write(ctx, byRecorder, func(u *unit) (err error) {
		now = u.now
		if open, err = u.all(); err != nil {
			return err
		}
		for _, r := range open {
			// A guide for a thousand recordings isn't read every time. What
			// starts now needs the latest, which may not be counted yet.
			if moved || r.State == StateRecording || !now.Before(r.connects()) {
				if err := s.follow(u, r); err != nil {
					return err
				}
			}
		}
		if _, err := s.replan(u, open); err != nil {
			return err
		}
		return s.startDue(u, open)
	})
	if err != nil {
		s.followed = false
		return nil, now, err
	}
	s.guide = guide
	return open, now, nil
}

// act is the part of a pass that works on what decide left: it runs the
// jobs, and freshens guides. It returns when to look again.
func (s *Scheduler) act(ctx context.Context, open []*Recording, now time.Time) time.Time {
	next := s.work(ctx, open, now, now.Add(lookEvery))
	s.freshenGuides(ctx, open, now)
	return next
}

// purgeLater has what deleted recordings left taken off the stream, unless
// that is under way. It may wait for a backup, which nothing else should.
func (s *Scheduler) purgeLater(ctx context.Context) {
	if len(s.proj.deleted()) == 0 || !s.purging.CompareAndSwap(false, true) {
		return
	}
	s.purges.Go(func() {
		defer s.purging.Store(false)
		s.purge(ctx)
	})
}

// purge takes what deleted recordings left off the stream.
func (s *Scheduler) purge(ctx context.Context) {
	for _, id := range s.proj.deleted() {
		if err := s.Events.Forget(ctx, topic, id); err != nil {
			if ctx.Err() == nil {
				s.Log.Error("a deleted recording's events can't be purged", "recording", id, "err", err)
			}
			return
		}
		s.proj.purged(id)
	}
}

// work has a job for each recording with something to do now. It returns when
// there's more to do, at the latest at next.
func (s *Scheduler) work(ctx context.Context, open []*Recording, now, next time.Time) time.Time {
	wake := func(at time.Time) {
		if at.After(now) {
			next = earlier(next, at)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	left := map[string]bool{}
	for _, r := range open {
		left[r.ID] = r.State != StateDone
		j := s.jobs[r.ID]
		switch r.State {
		case StateDone:
		case StateScheduled, StateWaiting:
			wake(r.connects())
			wake(r.EffectiveStart)
			wake(r.EffectiveEnd)
		case StateDeleting:
			switch {
			case j == nil || !j.erasing:
				s.erase(r, eraseEvery)
			case !j.over() || j.err == nil: // it's at it, or has just done it
			case now.Before(j.next):
				wake(j.next)
			default:
				s.erase(r, min(2*j.wait, eraseMax))
			}
		default:
			if j == nil {
				j = s.begin(ctx, r)
				s.jobs[r.ID] = j
			}
			if j.capture != nil {
				if r.StoppedAt.IsZero() {
					j.capture.SetEnd(r.EffectiveEnd)
				} else {
					j.capture.Stop()
				}
			}
			if r.State == StateRecording {
				wake(r.End) // then others may take over
				wake(r.EffectiveEnd)
			}
		}
	}
	// What has stopped without finishing waits for the next start.
	maps.DeleteFunc(s.jobs, func(id string, j *job) bool { return j.over() && !left[id] })
	return next
}

// replan works out the windows again and tells when neighbours share their
// padding. It returns what plan does, with copies of the recordings.
func (s *Scheduler) replan(u *unit, recs []*Recording) (map[string][]*Recording, error) {
	copies := make([]*Recording, len(recs))
	for i, r := range recs {
		copies[i] = r.clone() // they may go to clients, in a ConflictError
	}
	blocked := plan(copies, s.Config().Recording.MaxConcurrent, u.now)
	for i, r := range recs {
		c := copies[i]
		if !c.EffectiveStart.Equal(r.EffectiveStart) || !c.EffectiveEnd.Equal(r.EffectiveEnd) {
			e := planned{Effective: window{c.EffectiveStart, c.EffectiveEnd}}
			if c.rival != "" {
				e.Rivals = []string{c.rival}
			}
			if err := u.emit(r, e); err != nil {
				return nil, err
			}
		}
		if r.over(u.now) {
			if err := u.emit(r, ended{}); err != nil { // it has to make room at once
				return nil, err
			}
		}
	}
	return blocked, nil
}

// startDue turns recordings that are due into running ones, as far as there
// is room, and gives up on those whose time has passed.
func (s *Scheduler) startDue(u *unit, open []*Recording) error {
	now := u.now
	running := slices.DeleteFunc(slices.Clone(open), func(r *Recording) bool { return !s.connected(r) })
	var due []*Recording
	for _, r := range open {
		switch {
		case !r.planned():
		case !now.Before(r.connects()):
			due = append(due, r)
		case r.State == StateWaiting:
			if err := u.emit(r, unblocked{}); err != nil {
				return err
			}
		}
	}
	slices.SortStableFunc(due, func(a, b *Recording) int { return a.EffectiveStart.Compare(b.EffectiveStart) })
	for _, r := range due {
		if !now.Before(r.EffectiveEnd) {
			reason := Missed
			if r.State == StateWaiting {
				reason = Conflict
			}
			if err := s.fail(u, r, reason, ""); err != nil {
				return err
			}
			continue
		}
		var others []string // of the same playlist
		for _, o := range running {
			if r.limit > 0 && o.source == r.source {
				others = append(others, o.ID)
			}
		}
		full := r.limit > 0 && len(others) >= r.limit
		if len(running) >= s.Config().Recording.MaxConcurrent {
			full, others = true, nil
			for _, o := range running {
				others = append(others, o.ID)
			}
		}
		if full {
			if now.Before(r.EffectiveStart) || r.State == StateWaiting {
				continue // the one before has to let go first
			}
			if err := u.emit(r, blocked{others}); err != nil {
				return err
			}
			continue
		}
		dir := r.Dir
		if dir == "" {
			dir = finalize.Folder(r.ChannelName, r.Title, r.Start.Local(), r.ID)
		}
		if err := u.emit(r, began{Waited: r.State == StateWaiting, Dir: dir}); err != nil {
			return err
		}
		running = append(running, r)
	}
	return nil
}

// connected reports whether a recording has a connection, or is about to.
// One that only gets repaired after a restart has none.
func (s *Scheduler) connected(r *Recording) bool {
	if r.State == StateRecording {
		return true
	}
	c := s.captureOf(r)
	return c != nil && !closed(c.Done())
}

// captureOf returns a recording's capture, or nil if there is none.
func (s *Scheduler) captureOf(r *Recording) capture {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.jobs[r.ID]; j != nil {
		return j.capture
	}
	return nil
}

// observe adds to a recording what only its job knows.
func (s *Scheduler) observe(r *Recording) *Recording {
	switch r.State {
	case StateWaiting:
		r.Phase = Waiting
	case StateRecording:
		r.Phase = recorder.Connecting
		if c := s.captureOf(r); c != nil {
			status := c.Status()
			r.Phase = status.Phase
			r.live(status) // it's stored only when it's over
		}
	case StateEnding: // the capture is still writing its last pieces
		if c := s.captureOf(r); c != nil {
			r.live(c.Status())
		}
	}
	return r
}

// live takes over what a capture has so far, for clients to see.
func (r *Recording) live(s recorder.Status) {
	if s.Tracks == nil {
		return
	}
	r.ApplePlayable = s.ApplePlayable
	r.Duration, r.Bytes, r.Tracks = s.Duration, s.Bytes, s.Tracks
}

// fail ends a recording that has no media.
func (s *Scheduler) fail(u *unit, r *Recording, reason recorder.Reason, why string) error {
	if err := u.emit(r, failed{Reasons: []recorder.Reason{reason}, Error: why}); err != nil {
		return err
	}
	s.Log.Warn("a recording failed", "recording", r.ID, "reason", reason)
	return nil
}

// folder is where a recording's files are.
func (s *Scheduler) folder(r *Recording) string {
	return filepath.Join(s.Config().Paths.Recordings, r.Dir)
}

// removeFolder deletes a recording's files. Links that lead out of the
// recordings folder aren't followed.
func (s *Scheduler) removeFolder(r *Recording) error {
	// It's always as finalize.Folder makes it. Anything else could be
	// somebody else's, or all of them.
	dir := filepath.Clean(r.Dir)
	year, name := filepath.Split(dir)
	if len(year) != len("2006/") || strings.Contains(year, ".") || !strings.HasSuffix(name, " ["+r.ID[len(r.ID)-8:]+"]") {
		return fmt.Errorf("recording %s has no folder of its own", r.ID)
	}
	root, err := os.OpenRoot(s.Config().Paths.Recordings)
	if err != nil {
		return err
	}
	defer root.Close()
	// A folder that isn't there may be gone, or its disk is away. Years stay
	// when their recordings are deleted, so there would be at least those.
	if all, err := fs.ReadDir(root.FS(), "."); err != nil || len(all) == 0 {
		return cmp.Or(err, errors.New("the recordings folder is empty: its disk seems to be away"))
	}
	return root.RemoveAll(dir)
}
