package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"fibre-recorder/internal/auth"
)

// Whose recordings these are, and who may see them (decision 34). Nothing
// below the functions for clients knows of people.

// wantedBy reports whether a recording is somebody's, maybe among others'.
func (r *Recording) wantedBy(person string) bool { return slices.Contains(r.people, person) }

// view prepares a recording for somebody, or reports that it's none of their
// business.
func (s *Scheduler) view(r *Recording, by string) bool {
	r.Mine = r.wantedBy(by)
	if !s.separate(by) {
		return true
	}
	r.shared = len(r.people) > 1
	r.People = slices.DeleteFunc(r.People, func(p auth.Person) bool { return p.ID != by })
	return r.Mine
}

// separate is whether somebody sees only their own recordings.
func (s *Scheduler) separate(by string) bool {
	return s.Config().Recording.Separate && by != auth.Admin
}

// loadFor returns a recording as somebody sees it.
func (s *Scheduler) loadFor(ctx context.Context, now time.Time, by, id string) (*Recording, error) {
	r := s.proj.get(id)
	if r == nil {
		return nil, ErrNotFound
	}
	r.lapse(now)
	if err := s.enrich(ctx, []*Recording{r}, true); err != nil {
		return nil, err
	}
	if !s.view(r, by) {
		return nil, ErrNotFound
	}
	return r, nil
}

// discreet takes out of a ConflictError what isn't for somebody's eyes.
func (s *Scheduler) discreet(ctx context.Context, err error, by string) error {
	if conflict := new(ConflictError); errors.As(err, &conflict) {
		if err := s.enrich(ctx, conflict.Recordings, true); err != nil {
			return err
		}
		all := len(conflict.Recordings)
		conflict.Recordings = slices.DeleteFunc(conflict.Recordings, func(r *Recording) bool { return !s.view(r, by) })
		conflict.Others = all - len(conflict.Recordings)
	}
	return err
}

// hush takes out of the events which recordings of others were in the way.
func (s *Scheduler) hush(events []Event, by string) error {
	for i, e := range events {
		if e.Kind != EventConflict {
			continue
		}
		var detail map[string]any
		if err := json.Unmarshal(e.Detail, &detail); err != nil {
			return err
		}
		all, _ := detail["recordings"].([]any)
		own := []string{}
		for _, id := range all {
			id, _ := id.(string)
			if r := s.proj.get(id); r != nil && r.wantedBy(by) {
				own = append(own, id)
			}
		}
		detail["recordings"], detail["others"] = own, len(all)-len(own)
		var err error
		if events[i].Detail, err = json.Marshal(detail); err != nil {
			return err
		}
	}
	return nil
}

// errShared is a change to a recording that others want as it is.
var errShared = fmt.Errorf("%w: others want this recording, too; delete it to leave it to them", ErrState)

// same returns the recording that is what r would be: it follows the same
// programme. The guide may just have moved it, and the recording not yet.
func (s *Scheduler) same(ctx context.Context, open []*Recording, r *Recording) (*Recording, error) {
	for _, o := range open {
		if !o.claims() || !o.FollowGuide || !r.FollowGuide || o.ChannelID != r.ChannelID || o.Programme.Title != r.Programme.Title {
			continue
		}
		at := o.GuideStart
		best, ambiguous, err := s.showing(ctx, o)
		if err != nil {
			return nil, err
		}
		if best != nil && !ambiguous {
			at = best.Start
		}
		if at.Equal(r.GuideStart) {
			return o, nil
		}
	}
	return nil, nil
}

// join makes o, which is open, what r would have been as well: it gets the
// longer padding of the two.
func (s *Scheduler) join(u *unit, open []*Recording, o, r *Recording) error {
	before, after := o.PaddingBefore, max(o.PaddingAfter, r.PaddingAfter)
	if o.planned() {
		before = max(before, r.PaddingBefore)
	}
	if before == o.PaddingBefore && after == o.PaddingAfter {
		return nil
	}
	blocked := s.unplaced(open, u.now)
	if err := u.emit(o, changed{Start: o.Start, End: o.End, PaddingBefore: before, PaddingAfter: after, FollowGuide: o.FollowGuide,
		Asked: before != o.PaddingBefore}); err != nil {
		return err
	}
	return s.place(u, open, blocked, o)
}
