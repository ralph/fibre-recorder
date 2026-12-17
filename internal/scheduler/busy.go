package scheduler

import (
	"context"
	"slices"
	"time"

	"fibre-recorder/internal/events"
	"fibre-recorder/internal/library"
	"fibre-recorder/internal/store"
)

// BusyAhead is how soon a recording has to start to keep an update waiting.
const BusyAhead = 15 * time.Minute

// Busy returns the recordings that a restart now would harm: those that
// record or are being finished, and those due to start within BusyAhead,
// waiting ones included. None: it's a good time for an update (decision 36).
func (s *Scheduler) Busy(ctx context.Context) ([]*Recording, error) {
	now := s.now()
	var busy []*Recording
	for _, r := range s.proj.open() {
		r.lapse(now)
		switch r.Status() {
		case StatusRecording, StatusFinalizing:
			busy = append(busy, r)
		case StatusScheduled:
			if !r.EffectiveStart.After(now.Add(BusyAhead)) {
				busy = append(busy, r)
			}
		}
	}
	return busy, nil
}

// Hold runs f while nobody can book, with the recordings that are scheduled
// or record on a playlist's channels: for library.Delete. It writes nothing
// itself, so it takes only the writers' lock, not a unit.
func (s *Scheduler) Hold(ctx context.Context, playlist string, f func(claims []library.Claim) error) error {
	return s.Stream.Do(ctx, func() ([]events.Commit, error) { return nil, s.hold(ctx, playlist, f) })
}

func (s *Scheduler) hold(ctx context.Context, playlist string, f func(claims []library.Claim) error) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM channels WHERE playlist_id = ?`, playlist)
	channels, err := store.Collect(rows, err, func(row store.Scanner) (id string, err error) { return id, row.Scan(&id) })
	if err != nil {
		return err
	}
	now := s.now()
	var claims []library.Claim
	for _, r := range s.proj.open() {
		if r.lapse(now); r.claims() && slices.Contains(channels, r.ChannelID) {
			claims = append(claims, library.Claim{ID: r.ID, People: r.people})
		}
	}
	return f(claims)
}
