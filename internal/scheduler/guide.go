package scheduler

import (
	"context"
	"database/sql"
	"time"

	"github.com/ralph/fibre-recorder/internal/library"
)

const (
	// moveMax is how far from its first time a programme is looked for.
	moveMax = 3 * time.Hour
	// guideLead is how long before the start of a recording that follows the
	// guide it's kept fresh, until the end.
	guideLead = 30 * time.Minute
)

// follow moves a recording with its programme, if the guide has it at
// another time now (spec §6.5).
func (s *Scheduler) follow(ctx context.Context, tx *sql.Tx, r *Recording, now time.Time) error {
	if !r.FollowGuide || !r.claims() {
		return nil
	}
	running := r.State == StateRecording || r.Origin == Now
	best, ambiguous, err := s.showing(ctx, r)
	if err != nil {
		// The times it has are good enough to record for now.
		s.followed = false
		s.Log.Error("the guide can't be followed", "recording", r.ID, "err", err)
		return nil
	}
	if ambiguous {
		// Once is enough, until it's clear again.
		var last string
		err := tx.QueryRowContext(ctx, `SELECT coalesce((SELECT kind FROM recording_events WHERE recording_id = ? AND kind IN (?, ?) ORDER BY id DESC LIMIT 1), '')`,
			r.ID, string(EventGuideAmbiguous), string(EventMovedByGuide)).Scan(&last)
		if err != nil || last == string(EventGuideAmbiguous) {
			return err
		}
		return addEvent(ctx, tx, r.ID, now, EventGuideAmbiguous, nil)
	}
	if best == nil || !best.End.After(now) {
		return nil
	}
	start, end := best.Start, best.End
	if running { // only the end can move, and only to later
		start, end = r.Start, later(r.End, best.End)
	}
	end = earlier(end, start.Add(s.Config().Recording.MaxDuration.Duration))
	r.GuideStart = best.Start
	if start.Equal(r.Start) && end.Equal(r.End) || running && !end.After(r.End) {
		return nil
	}
	s.Log.Info("a recording moves with the guide", "recording", r.ID, "start", start, "end", end)
	detail := map[string]any{
		"from": map[string]any{"start": r.Start, "end": r.End},
		"to":   map[string]any{"start": start, "end": end},
	}
	r.Start, r.End = start, end
	return addEvent(ctx, tx, r.ID, now, EventMovedByGuide, detail)
}

// showing is where the guide has a recording's programme now. Nil: nowhere.
func (s *Scheduler) showing(ctx context.Context, r *Recording) (best *library.Programme, ambiguous bool, err error) {
	first := r.Programme.Start
	found, err := s.Library.Showings(ctx, r.ChannelID, r.Programme.Title, first.Add(-moveMax), first.Add(moveMax))
	if err != nil {
		return nil, false, err
	}
	best, ambiguous = nearest(found, r, r.State == StateRecording || r.Origin == Now)
	return best, ambiguous, nil
}

// nearest picks the programme that starts closest to where the guide last
// had it. Two that are equally close are ambiguous.
func nearest(found []library.Programme, r *Recording, running bool) (best *library.Programme, ambiguous bool) {
	var distance time.Duration
	// Where the programme ends if nobody makes it longer.
	last := earlier(r.End, r.GuideStart.Add(r.Programme.End.Sub(r.Programme.Start)))
	for i := range found {
		p := &found[i]
		if p.Episode != "" && r.Programme.Episode != "" && p.Episode != r.Programme.Episode {
			continue
		}
		// What starts after the end of a programme that is on isn't the
		// same one, but a repeat.
		if running && !p.Start.Before(last) {
			continue
		}
		d := p.Start.Sub(r.GuideStart).Abs()
		switch {
		case best == nil || d < distance:
			best, distance, ambiguous = p, d, false
		case d == distance:
			ambiguous = true
		}
	}
	return best, ambiguous
}

// freshenGuides has the guide loaded more often around the recordings that
// follow it.
func (s *Scheduler) freshenGuides(ctx context.Context, open []*Recording, now time.Time) {
	done := map[string]bool{}
	for _, r := range open {
		if !r.FollowGuide || !r.claims() || now.Before(r.EffectiveStart.Add(-guideLead)) || done[r.playlist] {
			continue
		}
		done[r.playlist] = true
		if err := s.Library.FreshenGuide(ctx, r.playlist); err != nil && ctx.Err() == nil {
			s.Log.Warn("the guide can't be loaded for a recording", "recording", r.ID, "err", err)
		}
	}
}
