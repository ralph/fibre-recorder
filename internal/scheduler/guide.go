package scheduler

import (
	"context"
	"time"

	"fibre-recorder/internal/library"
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
func (s *Scheduler) follow(u *unit, r *Recording) error {
	if !r.FollowGuide || !r.claims() {
		return nil
	}
	running := r.State == StateRecording || r.Origin == Now
	best, ambiguous, err := s.showing(u.ctx, r)
	if err != nil {
		// The times it has are good enough to record for now.
		s.followed = false
		s.Log.Error("the guide can't be followed", "recording", r.ID, "err", err)
		return nil
	}
	if ambiguous {
		if r.ambiguous {
			return nil // once is enough, until it's clear again
		}
		return u.emit(r, guideAmbiguous{})
	}
	if best == nil || !best.End.After(u.now) {
		return nil
	}
	start, end := best.Start, best.End
	if running { // only the end can move, and only to later
		start, end = r.Start, later(r.End, best.End)
	}
	end = earlier(end, start.Add(s.Config().Recording.MaxDuration.Duration))
	if start.Equal(r.Start) && end.Equal(r.End) || running && !end.After(r.End) {
		if best.Start.Equal(r.GuideStart) {
			return nil
		}
		return u.emit(r, guideSeen{best.Start})
	}
	s.Log.Info("a recording moves with the guide", "recording", r.ID, "start", start, "end", end)
	return u.emit(r, movedByGuide{From: window{r.Start, r.End}, To: window{start, end}, GuideStart: best.Start})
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
