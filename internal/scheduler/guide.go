package scheduler

import (
	"context"
	"database/sql"
	"slices"
	"time"

	"github.com/ralph/fibre-recorder/internal/episode"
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
	found, err := s.around(ctx, r.ChannelID, r.Programme.Title, r.Programme.Start)
	if err != nil {
		return nil, false, err
	}
	best, ambiguous = nearest(found, r, r.State == StateRecording || r.Origin == Now)
	return best, ambiguous, nil
}

// around returns the programmes of a title's show that start up to moveMax
// from at.
func (s *Scheduler) around(ctx context.Context, channelID, title string, at time.Time) ([]library.Programme, error) {
	show := showOf(title)
	return s.Library.Showings(ctx, channelID, func(t string) bool { return t == title || show != "" && showOf(t) == show }, at.Add(-moveMax), at.Add(moveMax))
}

// read recognises a programme of the guide.
func read(p *library.Programme) episode.Reading {
	return episode.Read(episode.Programme{Title: p.Title, Subtitle: p.Subtitle, Description: p.Description, Episode: p.Episode})
}

// told is what tells a booked programme apart from those around it.
type told struct {
	episode.Telling
	// Again is where the guide had the same episode once more when it was
	// booked. Finding it there doesn't mean that the programme has moved.
	Again []time.Time `json:"again,omitempty"`
}

// judge compares p with the programmes around it, which are where follow
// looks for it later.
func (s *Scheduler) judge(ctx context.Context, p *library.Programme) (t told, err error) {
	found, err := s.around(ctx, p.ChannelID, p.Title, p.Start)
	if err != nil {
		return told{}, err
	}
	var showings []episode.Showing
	for i := range found {
		showings = append(showings, episode.Showing{ID: read(&found[i]).ID, Start: found[i].Start, End: found[i].End})
	}
	mine := read(p)
	t.Telling = episode.Judge(mine.ID, showings)
	mine.ID = mine.ID.Only(t.Telling)
	for i := range found {
		if !found[i].Start.Equal(p.Start) && episode.Compare(mine.ID, showings[i].ID) == episode.Same {
			t.Again = append(t.Again, found[i].Start)
		}
	}
	return t, nil
}

// How well a programme fits a recording.
const (
	sameTitle = iota + 1
	sameEpisode
)

// fit compares a programme of the same show with a recording's. 0: it's another one.
func fit(p *library.Programme, r *Recording, mine episode.Reading) int {
	is := read(p)
	verdict := episode.Compare(mine.ID, is.ID)
	titled := p.Title == r.Programme.Title
	switch {
	case verdict == episode.Other, verdict == episode.Same && slices.ContainsFunc(r.Told.Again, p.Start.Equal):
		return 0
	case verdict == episode.Same && (titled || is.Repeat == mine.Repeat): // the guide may write the title in another way now
		return sameEpisode
	case titled:
		return sameTitle
	}
	return 0
}

// nearest picks the programme that is the recording's episode. If the guide
// has it more than once, or doesn't let episodes be told apart, it's the one
// that starts closest to where the guide last had it. Two that are equally
// close are ambiguous.
func nearest(found []library.Programme, r *Recording, running bool) (best *library.Programme, ambiguous bool) {
	var distance time.Duration
	fits := 0
	// Where the programme ends if nobody makes it longer.
	last := earlier(r.End, r.GuideStart.Add(r.Programme.End.Sub(r.Programme.Start)))
	mine := episode.Read(episode.Programme{Title: r.Programme.Title, Subtitle: r.Programme.Subtitle, Description: r.Programme.Description, Episode: r.Programme.Episode})
	// A booking from before there was Told has only its number.
	mine.ID = mine.ID.Only(r.Told.Telling)
	for i := range found {
		p := &found[i]
		// What starts after the end of a programme that is on isn't the
		// same one, but a repeat.
		if running && !p.Start.Before(last) {
			continue
		}
		f := fit(p, r, mine)
		if f == 0 || f < fits {
			continue
		}
		d := p.Start.Sub(r.GuideStart).Abs()
		switch {
		case f > fits || d < distance:
			best, distance, fits, ambiguous = p, d, f, false
		case p.Start.Equal(best.Start): // in the guide twice, with two titles
			if p.Title == r.Programme.Title {
				best = p
			}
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

// showOf is a title's show.
func showOf(title string) string { return episode.Read(episode.Programme{Title: title}).Show }
