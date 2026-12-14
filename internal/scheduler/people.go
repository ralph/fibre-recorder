package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"fibre-recorder/internal/auth"
)

// Whose recordings these are, and who may see them (decision 34). Nothing
// below the functions for clients knows of people.

// wantedBy reports whether a recording is somebody's, maybe among others'.
func (r *Recording) wantedBy(person string) bool {
	return slices.ContainsFunc(r.People, func(p auth.Person) bool { return p.ID == person })
}

// view prepares a recording for somebody, or reports that it's none of their
// business.
func (s *Scheduler) view(r *Recording, by string) bool {
	r.Mine = r.wantedBy(by)
	if !s.separate(by) {
		return true
	}
	r.shared = len(r.People) > 1
	r.People = slices.DeleteFunc(r.People, func(p auth.Person) bool { return p.ID != by })
	return r.Mine
}

// separate is whether somebody sees only their own recordings.
func (s *Scheduler) separate(by string) bool {
	return s.Config().Recording.Separate && by != auth.Admin
}

// loadFor returns a recording as somebody sees it.
func (s *Scheduler) loadFor(ctx context.Context, q querier, now time.Time, by, id string) (*Recording, error) {
	r, err := load(ctx, q, now, id)
	if err == nil && !s.view(r, by) {
		return nil, ErrNotFound
	}
	return r, err
}

// discreet takes out of a ConflictError what isn't for somebody's eyes.
func (s *Scheduler) discreet(err error, by string) error {
	if conflict := new(ConflictError); errors.As(err, &conflict) {
		all := len(conflict.Recordings)
		conflict.Recordings = slices.DeleteFunc(conflict.Recordings, func(r *Recording) bool { return !s.view(r, by) })
		conflict.Others = all - len(conflict.Recordings)
	}
	return err
}

// want notes that a recording is somebody's, too.
func want(ctx context.Context, tx *sql.Tx, id, by string) error {
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO recording_people (recording_id, person_id) VALUES (?, ?)`, id, by)
	return err
}

// leave takes somebody off a recording that others want, too.
func leave(ctx context.Context, tx *sql.Tx, id, by string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM recording_people WHERE recording_id = ? AND person_id = ?`, id, by)
	return err
}

// errShared is a change to a recording that others want as it is.
var errShared = fmt.Errorf("%w: others want this recording, too; delete it to leave it to them", ErrState)

// same returns the recording that is what r would be: it follows the same
// programme.
func same(open []*Recording, r *Recording) *Recording {
	i := slices.IndexFunc(open, func(o *Recording) bool {
		return o.claims() && o.FollowGuide && r.FollowGuide && o.ChannelID == r.ChannelID &&
			o.GuideStart.Equal(r.GuideStart) && o.Programme.Title == r.Programme.Title
	})
	if i < 0 {
		return nil
	}
	return open[i]
}

// join makes o, which is open, what r would have been as well: it gets the
// longer padding of the two.
func (s *Scheduler) join(ctx context.Context, tx *sql.Tx, open []*Recording, o, r *Recording, now time.Time) error {
	before, after := o.PaddingBefore, max(o.PaddingAfter, r.PaddingAfter)
	if o.planned() {
		before = max(before, r.PaddingBefore)
	}
	if before == o.PaddingBefore && after == o.PaddingAfter {
		return nil
	}
	blocked := s.unplaced(open, now)
	if before != o.PaddingBefore {
		o.AskedAt = now
	}
	o.PaddingBefore, o.PaddingAfter = before, after
	if err := addEvent(ctx, tx, o.ID, now, EventChanged, map[string]any{"start": o.Start, "end": o.End}); err != nil {
		return err
	}
	return s.place(ctx, tx, open, blocked, o, now)
}
