package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// maxPosition is far beyond any recording.
const maxPosition = 1000 * time.Hour

// Position returns how far somebody has watched a recording: 0 if they
// haven't, or to the end (decision 55). Whether they may see the recording
// is the caller's to check.
func (s *Scheduler) Position(ctx context.Context, by, id string) (time.Duration, error) {
	var millis int64
	err := s.DB.QueryRowContext(ctx, `SELECT position_ms FROM recording_positions WHERE recording_id = ? AND person_id = ?`, id, by).Scan(&millis)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return time.Duration(millis) * time.Millisecond, err
}

// SetPosition keeps how far somebody has watched a recording, on any of
// their devices: the last one to say so counts. Nobody else sees it, so the
// event channel doesn't hear of it.
func (s *Scheduler) SetPosition(ctx context.Context, by, id string, at time.Duration) error {
	if at < 0 || at > maxPosition {
		return invalid("the position must be between 0 and %d seconds", int(maxPosition.Seconds()))
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		r, err := s.loadFor(ctx, tx, s.now(), by, id)
		if err != nil {
			return err
		}
		if r.planned() || r.State == StateDeleting {
			return fmt.Errorf("%w: there's nothing to watch", ErrState)
		}
		if at < time.Millisecond {
			return forgetPosition(ctx, tx, id, by)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO recording_positions (recording_id, person_id, position_ms) VALUES (?, ?, ?)
			ON CONFLICT DO UPDATE SET position_ms = excluded.position_ms WHERE position_ms <> excluded.position_ms`, id, by, at.Milliseconds())
		return err
	})
}

func forgetPosition(ctx context.Context, tx *sql.Tx, id, by string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM recording_positions WHERE recording_id = ? AND person_id = ?`, id, by)
	return err
}
