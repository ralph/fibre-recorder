package scheduler

import (
	"context"
	"time"

	"fibre-recorder/internal/library"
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
	return busy, s.enrich(ctx, busy, false)
}

// Hold runs f while nobody can book, with the recordings that are scheduled
// or record on a playlist's channels: for library.Delete.
func (s *Scheduler) Hold(ctx context.Context, f func(claims func(playlist string) ([]library.Claim, error)) error) error {
	s.writing.Lock()
	defer s.writing.Unlock()
	return f(func(playlist string) ([]library.Claim, error) {
		now := s.now()
		open := s.proj.open()
		if err := s.enrich(ctx, open, false); err != nil {
			return nil, err
		}
		var claims []library.Claim
		for _, r := range open {
			if r.lapse(now); r.claims() && r.playlist == playlist {
				claims = append(claims, library.Claim{ID: r.ID, People: r.people})
			}
		}
		return claims, nil
	})
}
