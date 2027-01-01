package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ralph/fibre-recorder/internal/auth"
	"github.com/ralph/fibre-recorder/internal/episode"
	"github.com/ralph/fibre-recorder/internal/library"
	"github.com/ralph/fibre-recorder/internal/series"
	"github.com/ralph/fibre-recorder/internal/store"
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
	if s.separate(by) {
		r.Series = slices.DeleteFunc(r.Series, func(o SeriesOf) bool { return !slices.Contains(o.People, by) })
	}
	return s.viewPeople(&r.People, &r.Mine, &r.shared, by)
}

// viewPeople is view for anything that is somebody's.
func (s *Scheduler) viewPeople(people *[]auth.Person, mine, shared *bool, by string) bool {
	other := func(p auth.Person) bool { return p.ID != by }
	*mine = slices.ContainsFunc(*people, func(p auth.Person) bool { return !other(p) })
	if !s.separate(by) {
		return true
	}
	*shared = *shared || len(*people) > 1 // it may have been viewed before
	*people = slices.DeleteFunc(*people, other)
	return *mine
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

// hush takes out of the events which recordings of others were in the way.
func (s *Scheduler) hush(ctx context.Context, events []Event, by string) error {
	for i, e := range events {
		if e.Kind != EventConflict {
			continue
		}
		var detail map[string]any
		if err := json.Unmarshal(e.Detail, &detail); err != nil {
			return err
		}
		rows, err := s.DB.QueryContext(ctx, `SELECT value FROM json_each(?, '$.recordings') JOIN recording_people ON recording_id = value AND person_id = ?`,
			string(e.Detail), by)
		own, err := store.Collect(rows, err, func(row store.Scanner) (id string, err error) { err = row.Scan(&id); return id, err })
		if err != nil {
			return err
		}
		all, _ := detail["recordings"].([]any)
		detail["recordings"], detail["others"] = append([]string{}, own...), len(all)-len(own)
		if events[i].Detail, err = json.Marshal(detail); err != nil {
			return err
		}
	}
	return nil
}

// want notes that a recording is somebody's, too, and whether they have booked
// it by hand.
func want(ctx context.Context, tx *sql.Tx, id, by string, byHand bool) error {
	res, err := tx.ExecContext(ctx, `INSERT INTO recording_people (recording_id, person_id, by_hand) VALUES (?, ?, ?)
		ON CONFLICT DO UPDATE SET by_hand = excluded.by_hand WHERE excluded.by_hand > by_hand`, id, by, byHand)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err // they wanted it already
	}
	return touch(ctx, tx, id)
}

// leave takes somebody off a recording that others want, too, and forgets
// how far they have watched it.
func leave(ctx context.Context, tx *sql.Tx, id, by string) error {
	if err := touch(ctx, tx, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM recording_people WHERE recording_id = ? AND person_id = ?`, id, by); err != nil {
		return err
	}
	// Their series don't want the episode any more, unless others have the
	// same one.
	if _, err := tx.ExecContext(ctx, `UPDATE series_episodes SET state = ? WHERE recording_id = ? AND state = ?
		AND series_id IN (SELECT series_id FROM series_people WHERE person_id = ?)
		AND NOT EXISTS (SELECT 1 FROM series_people WHERE series_id = series_episodes.series_id AND person_id <> ?)`, string(series.Skipped), id, string(series.Planned), by, by); err != nil {
		return err
	}
	return forgetPosition(ctx, tx, id, by)
}

// errShared is a change to a recording that others want as it is.
var errShared = fmt.Errorf("%w: others want this recording, too; delete it to leave it to them", ErrState)

// same returns the recording that is what r would be: it follows the same
// programme. The guide may just have moved it, and the recording not yet.
func (s *Scheduler) same(ctx context.Context, open []*Recording, r *Recording) (*Recording, error) {
	if !r.FollowGuide {
		return nil, nil
	}
	mine := r.Programme.entry()
	for _, o := range open {
		// The guide is asked only for those that can be it.
		if !o.claims() || !o.FollowGuide || o.ChannelID != r.ChannelID ||
			o.Programme.Start.Sub(r.GuideStart).Abs() > moveMax {
			continue
		}
		before, i := o.booked()
		if before[i].Show != mine.Show {
			continue
		}
		at, end := o.GuideStart, o.End
		best, ambiguous, err := s.showing(ctx, o)
		if err != nil && best == nil {
			return nil, err
		}
		is := before[i]
		if best == nil {
			continue // it's gone, so what the guide has there is another one
		}
		if !ambiguous {
			at, end, is = best.Start, best.End, read([]library.Programme{*best})[0]
		}
		// The guide may have it twice, with two titles. But nobody gets less
		// than they asked for.
		if at.Equal(r.GuideStart) && !r.End.After(end) && episode.Compare(is.ID, mine.ID) != episode.Other && (is.Title == mine.Title || is.Repeat == mine.Repeat) {
			return o, nil
		}
	}
	return nil, nil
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
