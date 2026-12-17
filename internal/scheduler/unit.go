package scheduler

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"fibre-recorder/internal/events"

	"github.com/google/uuid"
)

// byRecorder is who the scheduler's own commits are by.
const byRecorder = "recorder"

// appendTimeout is how long a unit's commits may take to be written and
// applied.
const appendTimeout = time.Minute

// unit is one command's work (decision 46): copies of the recordings it looks
// at, and the events it decides on, a commit for each recording. A recording
// changes only through emit, which applies the event to the copy as the
// projection will.
type unit struct {
	s   *Scheduler
	ctx context.Context
	now time.Time
	by  string

	recs    map[string]*Recording // the copies, by id
	open    []*Recording          // all that aren't done, once asked for
	commits map[string]*events.Commit
	order   []string // of the commits
}

// write runs f on a unit, and then appends what it decided and waits until
// the projection has it. Units run one at a time. If f fails, nothing is
// written.
func (s *Scheduler) write(ctx context.Context, by string, f func(u *unit) error) error {
	err := s.writeLocked(ctx, by, f)
	if s.wrote != nil {
		s.wrote()
	}
	return err
}

func (s *Scheduler) writeLocked(ctx context.Context, by string, f func(u *unit) error) error {
	s.writing.Lock()
	defer s.writing.Unlock()
	u := &unit{s: s, ctx: ctx, now: s.now(), by: by, recs: map[string]*Recording{}, commits: map[string]*events.Commit{}}
	if err := f(u); err != nil {
		return err
	}
	if len(u.order) == 0 {
		return nil
	}
	// Once it's decided, it's written, also if the caller has gone.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), appendTimeout)
	defer cancel()
	last := s.follower.Position()
	for _, id := range u.order {
		seq, err := s.append(ctx, last, *u.commits[id])
		if err != nil {
			return fmt.Errorf("recording %s: %w", id, err)
		}
		last = seq
	}
	return s.follower.Wait(ctx, last)
}

// get returns a recording to decide on, or ErrNotFound.
func (u *unit) get(id string) (*Recording, error) {
	if r := u.recs[id]; r != nil {
		return r, nil
	}
	r := u.s.proj.get(id)
	if r == nil {
		return nil, ErrNotFound
	}
	if err := u.s.enrich(u.ctx, []*Recording{r}, false); err != nil {
		return nil, err
	}
	u.take(r)
	return r, nil
}

// all returns the recordings that aren't done, in the order they were
// booked.
func (u *unit) all() ([]*Recording, error) {
	if u.open != nil {
		return u.open, nil
	}
	var fresh []*Recording
	for _, r := range u.s.proj.open() {
		if u.recs[r.ID] == nil {
			fresh = append(fresh, r)
		}
	}
	if err := u.s.enrich(u.ctx, fresh, false); err != nil {
		return nil, err
	}
	for _, r := range fresh {
		u.take(r)
	}
	open := []*Recording{}
	for _, r := range u.recs {
		if r.State != StateDone {
			open = append(open, r)
		}
	}
	slices.SortFunc(open, func(a, b *Recording) int { return strings.Compare(a.ID, b.ID) })
	u.open = open
	return open, nil
}

// take adds a recording that was read to the unit. One whose time is over
// ends now (spec §5).
func (u *unit) take(r *Recording) {
	u.recs[r.ID] = r
	if r.State == StateRecording && !u.now.Before(r.EffectiveEnd) {
		u.emit(r, ended{})
	}
}

// add adds a recording that is booked now. Its first event makes it.
func (u *unit) add(r *Recording, b booked) {
	u.recs[r.ID] = r
	if u.open != nil {
		u.open = append(u.open, r)
	}
	u.emit(r, b)
}

// emit decides on an event: it applies it to the recording, and it will be
// written with the unit. It returns an ErrState if the event's step isn't
// possible now.
func (u *unit) emit(r *Recording, e event) error {
	if s, ok := e.(stepper); ok && !r.can(s.step()) {
		return fmt.Errorf("%w: %s while %s", ErrState, s.step(), r.State)
	}
	if n, ok := e.(noted); ok && r.told >= maxEvents && !slices.Contains(uncapped, n.Kind) {
		return nil // it wouldn't be told
	}
	data, err := encode(e)
	if err != nil {
		panic(err) // only our own types, and what the recorder said
	}
	take(r, e, u.now)
	c := u.commits[r.ID]
	if c == nil {
		c = &events.Commit{ID: uuid.Must(uuid.NewV7()).String(), By: u.by, At: u.now}
		u.commits[r.ID] = c
		u.order = append(u.order, r.ID)
	}
	c.Events = append(c.Events, events.Event{Topic: topic, ID: r.ID, Kind: e.kind(), Data: data})
	return nil
}
