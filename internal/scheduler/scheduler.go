// Package scheduler keeps the recordings: it books them, starts and ends them
// in time, has them finalized, and goes on after a restart (spec §5, §6).
//
// The database is the only truth. Bookings change it and wake up Run, which
// compares it with what is going on and does what is due. A restart is
// nothing special: nothing is going on yet.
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

	"github.com/ralph/fibre-recorder/internal/clock"
	"github.com/ralph/fibre-recorder/internal/config"
	"github.com/ralph/fibre-recorder/internal/finalize"
	"github.com/ralph/fibre-recorder/internal/library"
	"github.com/ralph/fibre-recorder/internal/playback"
	"github.com/ralph/fibre-recorder/internal/recorder"
	"github.com/ralph/fibre-recorder/internal/source"
)

// lookEvery is how often Run looks at everything, if nothing is due before:
// the guide may have changed, or the clock. It only reads then, so that the
// disks can sleep.
const lookEvery = 30 * time.Second

// passRetry is how soon Run tries again after an error, like a database that
// is locked for long: a recording may be about to start.
const passRetry = 2 * time.Second

// Options configures New. All but Writer are required.
type Options struct {
	DB *sql.DB
	// Writer runs the scheduler's transactions: store.Writer. Without it,
	// DB does.
	Writer  *sql.DB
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

	mu   sync.Mutex
	jobs map[string]*job // by recording

	// guide is the library's GuideChanges that every recording has followed.
	// Only pass uses it.
	guide    uint64
	followed bool // false until the first pass, and after an error

	// series is set when the rules have to be looked at: after every change
	// to a recording or a rule.
	series atomic.Bool

	feed *feed // for the event channel

	// For tests.
	capture     func(ctx context.Context, j recorder.Job) capture
	statusEvery time.Duration // how often a capture's progress is stored
	commit      func(*sql.Tx) error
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

// New returns a Scheduler. Run does the work.
func New(o Options) *Scheduler {
	o.Writer = cmp.Or(o.Writer, o.DB)
	s := &Scheduler{Options: o, wake: make(chan struct{}, 1), jobs: map[string]*job{}, statusEvery: 5 * time.Second, commit: (*sql.Tx).Commit, feed: newFeed()}
	s.series.Store(true)
	s.capture = func(ctx context.Context, j recorder.Job) capture {
		r := o.Config().Recording
		rec := &recorder.Recorder{Runner: o.Runner, Fetch: o.Fetch, Clock: o.Clock, Log: o.Log, Free: o.Free,
			Reserve: int64(r.DiskReserve), Tolerance: r.GapTolerance.Duration, Proxy: o.Proxy}
		return rec.Start(ctx, j)
	}
	return s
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
	now := s.now()
	next := now.Add(lookEvery)
	guide := s.Library.GuideChanges()
	moved := !s.followed || guide != s.guide
	s.followed = true
	series := s.series.Swap(false) || moved
	var open []*Recording
	var guides map[string]*channelGuide
	if series {
		var err error
		if guides, err = s.seriesGuides(ctx, now); err != nil {
			// The rules read them themselves.
			s.Log.Error("the guide can't be read for series", "err", err)
			guides = map[string]*channelGuide{}
		}
	}
	err := s.tx(ctx, func(tx *sql.Tx) (err error) {
		if open, err = findOpen(ctx, tx, now); err != nil {
			return err
		}
		for _, r := range open {
			// A guide for a thousand recordings isn't read every time. What
			// starts now needs the latest, which may not be counted yet.
			if moved || r.State == StateRecording || !now.Before(r.connects()) {
				if err := s.follow(ctx, tx, r, now); err != nil {
					return err
				}
			}
		}
		if series {
			if open, err = s.trySeries(ctx, tx, guides, open, now); err != nil {
				return err
			}
		}
		if _, err := s.replan(ctx, tx, open, now); err != nil {
			return err
		}
		if err := s.startDue(ctx, tx, open, now); err != nil {
			return err
		}
		return s.saveAll(ctx, tx, open, now)
	})
	if err != nil {
		s.followed = false
		s.series.Store(true)
		return next, err
	}
	s.guide = guide
	next = s.work(ctx, open, now, next)
	s.freshenGuides(ctx, open, now)
	return next, nil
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
// padding. It returns what plan does.
func (s *Scheduler) replan(ctx context.Context, tx *sql.Tx, recs []*Recording, now time.Time) (map[string][]*Recording, error) {
	type window struct{ start, end time.Time }
	before := map[string]window{}
	for _, r := range recs {
		before[r.ID] = window{r.EffectiveStart, r.EffectiveEnd}
	}
	blocked := plan(recs, s.Config().Recording.MaxConcurrent, now)
	for _, r := range recs {
		r.lapse(now) // it may have to make room at once
		if r.rival == "" || before[r.ID].end.Equal(r.EffectiveEnd) && before[r.ID].start.Equal(r.EffectiveStart) {
			continue
		}
		if err := addEvent(ctx, tx, r.ID, now, EventConflict, map[string]any{"recordings": []string{r.rival}, "start": r.EffectiveStart, "end": r.EffectiveEnd}); err != nil {
			return nil, err
		}
	}
	return blocked, nil
}

// startDue turns recordings that are due into running ones, as far as there
// is room, and gives up on those whose time has passed.
func (s *Scheduler) startDue(ctx context.Context, tx *sql.Tx, open []*Recording, now time.Time) error {
	running := slices.DeleteFunc(slices.Clone(open), func(r *Recording) bool { return !s.connected(r) })
	var due []*Recording
	for _, r := range open {
		switch {
		case !r.planned():
		case !now.Before(r.connects()):
			due = append(due, r)
		case r.State == StateWaiting:
			if err := r.take(ctx, tx, now, move{step: stepUnblock}); err != nil {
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
			if err := s.fail(ctx, tx, r, now, reason, nil); err != nil {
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
			if err := r.take(ctx, tx, now, move{step: stepBlock, detail: map[string]any{"recordings": others}}); err != nil {
				return err
			}
			continue
		}
		r.Waited, r.StartedAt = r.State == StateWaiting, now
		if r.Dir == "" {
			r.Dir = finalize.Folder(r.ChannelName, r.Title, r.Start.Local(), r.ID)
		}
		if err := r.take(ctx, tx, now, move{step: stepStart}); err != nil {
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
	case StateRecording, StateEnding, StateDeleting: // a capture may still be at it
		if r.State == StateRecording {
			r.Phase = recorder.Connecting
		}
		if c := s.captureOf(r); c != nil {
			status := c.Status()
			if r.State == StateRecording {
				r.Phase = status.Phase
			}
			r.progress(status) // it's stored when the capture ends
		}
	}
	return r
}

// fail ends a recording that has no media.
func (s *Scheduler) fail(ctx context.Context, tx *sql.Tx, r *Recording, now time.Time, reason recorder.Reason, detail map[string]any) error {
	reasons := []recorder.Reason{reason}
	d := map[string]any{"reasons": reasons}
	maps.Copy(d, detail)
	if err := r.take(ctx, tx, now, move{step: stepFail, reasons: reasons, detail: d}); err != nil {
		return err
	}
	s.Log.Warn("a recording failed", "recording", r.ID, "reason", reason)
	return nil
}

func (s *Scheduler) saveAll(ctx context.Context, tx *sql.Tx, recs []*Recording, now time.Time) error {
	for _, r := range recs {
		if err := save(ctx, tx, r, now); err != nil {
			return err
		}
	}
	return nil
}

// tx runs f in a transaction that has the write lock from the start, so
// that what f reads is still true when it writes.
func (s *Scheduler) tx(ctx context.Context, f func(tx *sql.Tx) error) error {
	tx, err := s.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	t := &touched{people: map[subject][]string{}}
	pending.Store(tx, t)
	defer pending.Delete(tx)
	if err := f(tx); err != nil {
		return err
	}
	if err := s.commit(tx); err != nil {
		return err
	}
	// Two commits may reach the feed the other way round. That's no harm:
	// an event carries the recording as it is when it's sent, not the change.
	for _, what := range t.all {
		s.feed.note(what, t.people[what])
	}
	if len(t.all) > 0 {
		s.series.Store(true)
	}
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
