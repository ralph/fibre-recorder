package scheduler

import (
	"context"
	"fmt"
	"time"

	"fibre-recorder/internal/store"
)

// BusyAhead is how soon a recording has to start to keep an update waiting.
const BusyAhead = 15 * time.Minute

// Busy describes the recordings that a restart now would harm: those that
// record or wait for room, those that are being finished, and those that
// start within BusyAhead. None: it's a good time for an update. It needs only
// the database, so it works while the server runs (decision 36). Times are
// in now's location.
func Busy(ctx context.Context, q querier, now time.Time) ([]string, error) {
	rs, err := find(ctx, q, now, `WHERE state IN (?, ?, ?, ?) OR (state = ? AND effective_start <= ?) ORDER BY effective_start, id`,
		StateWaiting, StateRecording, StateEnding, StateJoining, StateScheduled, store.Time(now.Add(BusyAhead)))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range rs {
		name := fmt.Sprintf("%q (%s)", r.Title, r.ChannelName)
		switch r.State {
		case StateScheduled:
			out = append(out, fmt.Sprintf("%s starts at %s", name, r.EffectiveStart.In(now.Location()).Format("15:04")))
		case StateWaiting, StateRecording:
			out = append(out, fmt.Sprintf("%s records until %s", name, r.EffectiveEnd.In(now.Location()).Format("15:04")))
		default:
			out = append(out, name+" is being finished")
		}
	}
	return out, nil
}
