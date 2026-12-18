package scheduler

import (
	"context"
	"time"
)

// BusyAhead is how soon a recording has to start to keep an update waiting.
const BusyAhead = 15 * time.Minute

// Busy returns the recordings that a restart now would harm: those that
// record or are being finished, and those due to start within BusyAhead,
// waiting ones included. None: it's a good time for an update. It needs only
// the database, so it works while the server runs (decision 36).
func Busy(ctx context.Context, q querier, now time.Time) ([]*Recording, error) {
	open, err := findOpen(ctx, q, now)
	if err != nil {
		return nil, err
	}
	var busy []*Recording
	for _, r := range open {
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
