package scheduler

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/recorder"
	"github.com/ralph/fibre-recorder/internal/store"
)

// states are all there are.
var states = []State{StateScheduled, StateWaiting, StateRecording, StateEnding, StateJoining, StatePending, StateTidying, StateDone, StateDeleting}

// testStore opens a database of its own.
func testStore(t *testing.T) *store.Store {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(t.Context(), filepath.Join(dir, "fr.db"), filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// stored puts a recording into the database in a transaction that the
// caller rolls back.
func stored(t *testing.T, st *store.Store, r *Recording) *sql.Tx {
	t.Helper()
	tx, err := st.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	now := r.EffectiveStart
	r.Origin, r.Title, r.Start, r.AskedAt, r.CreatedAt, r.UpdatedAt = Manual, "T", now, now, now, now
	if r.End.IsZero() {
		r.End = r.EffectiveEnd
	}
	if err := insert(t.Context(), tx, r); err != nil {
		t.Fatal(err)
	}
	return tx
}

// What each step leaves when it's taken from a state that shows no outcome
// yet (Outcome given: from one that shows it already): the outcome, whether
// it has finished now, and the history.
var taken = map[step]struct {
	outcome  recorder.Outcome
	finished bool
	history  string
}{
	stepBlock:    {"", false, `conflict {"x":1}`},
	stepUnblock:  {"", false, ``},
	stepStart:    {"", false, ``},
	stepEnd:      {"", false, ``},
	stepStop:     {"", false, `stopped {"x":1}`},
	stepCapture:  {recorder.Completed, false, ``},
	stepDefer:    {"", true, `finished {"reasons":["gaps"]}; mp4_pending {"x":1}`},
	stepJoin:     {"", true, `finished {"reasons":["gaps"]}`},
	stepTidy:     {"", false, ``},
	stepFail:     {recorder.Failed, true, `failed {"x":1}`},
	stepCancel:   {Cancelled, true, `cancelled {"x":1}`},
	stepDelete:   {"", false, ``},
	stepWithdraw: {"", false, ``},
}

// Every step from every state: allowed or ErrState, and what it leaves in
// the row and in the history.
func TestTake(t *testing.T) {
	st := testStore(t)
	now := time.Date(2026, 12, 18, 20, 0, 0, 0, time.UTC)
	n := 0
	for s, def := range steps {
		for _, from := range states {
			n++
			r := &Recording{ID: fmt.Sprintf("r%03d", n), State: from, EffectiveStart: now, EffectiveEnd: now.Add(time.Hour), Reasons: []recorder.Reason{recorder.Gaps}}
			_, showed := statusOf[from]
			if !showed {
				r.Outcome = recorder.Partial // it shows it already
			}
			tx := stored(t, st, r)
			m := move{step: s, detail: map[string]any{"x": 1}}
			if s == stepCapture {
				m.outcome, m.reasons = recorder.Completed, r.Reasons
			}
			err := r.take(t.Context(), tx, now, m)
			if !slices.Contains(def.from, from) {
				if !errors.Is(err, ErrState) || r.State != from {
					t.Errorf("%s while %s: %v, state %s; want ErrState", s, from, err, r.State)
				}
				tx.Rollback()
				continue
			}
			if err != nil {
				t.Fatalf("%s while %s: %v", s, from, err)
			}
			got, err := load(t.Context(), tx, now, r.ID)
			if err != nil {
				t.Fatal(err)
			}
			want := taken[s]
			if !showed { // it doesn't conclude again
				want.finished = want.outcome == recorder.Failed || want.outcome == Cancelled
				want.history = strings.TrimPrefix(want.history, `finished {"reasons":["gaps"]}; `)
				want.history = strings.TrimPrefix(want.history, `finished {"reasons":["gaps"]}`)
				if want.outcome == "" {
					want.outcome = recorder.Partial
				}
			}
			if got.State != def.to || got.Outcome != want.outcome || got.FinishedAt.Equal(now) != want.finished {
				t.Errorf("%s while %s: %s, outcome %q, finished at %v", s, from, got.State, got.Outcome, got.FinishedAt)
			}
			if got := strings.Join(history(t, tx, r.ID), "; "); got != want.history {
				t.Errorf("%s while %s: history %q, want %q", s, from, got, want.history)
			}
			tx.Rollback()
		}
	}
}

func history(t *testing.T, tx *sql.Tx, id string) []string {
	t.Helper()
	rows, err := tx.QueryContext(t.Context(), `SELECT kind, coalesce(detail, '') FROM recording_events WHERE recording_id = ? ORDER BY id`, id)
	out, err := store.Collect(rows, err, func(row store.Scanner) (string, error) {
		var kind, detail string
		err := row.Scan(&kind, &detail)
		return strings.TrimSpace(kind + " " + detail), err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// listedStatus says in SQL what lapse and Status say in Go, and migration
// 009 filled the column as save does.
func TestListedStatus(t *testing.T) {
	st := testStore(t)
	migration, err := os.ReadFile("../store/migrations/009_recording_status.sql")
	if err != nil {
		t.Fatal(err)
	}
	backfill := regexp.MustCompile(`(?s)UPDATE recordings SET status = .*?;`).Find(migration)
	now := time.Date(2026, 12, 18, 20, 0, 0, 0, time.UTC)
	n := 0
	for _, state := range states {
		for _, end := range []time.Time{now.Add(-time.Second), now, now.Add(time.Second)} {
			n++
			r := &Recording{ID: fmt.Sprintf("s%03d", n), State: state, Outcome: recorder.Partial, EffectiveStart: now.Add(-time.Hour), EffectiveEnd: end}
			tx := stored(t, st, r)
			got, err := load(t.Context(), tx, now, r.ID)
			if err != nil {
				t.Fatal(err)
			}
			var inSQL, filled string
			if err := tx.QueryRowContext(t.Context(), `SELECT `+listedStatus+` FROM recordings r WHERE id = ?`, store.Time(now), r.ID).Scan(&inSQL); err != nil {
				t.Fatal(err)
			}
			if inGo := got.Status(); string(inGo) != inSQL {
				t.Errorf("%s, end %v: SQL says %s, Go %s", state, end.Sub(now), inSQL, inGo)
			}
			if _, err := tx.ExecContext(t.Context(), string(backfill)); err != nil {
				t.Fatal(err)
			}
			if err := tx.QueryRowContext(t.Context(), `SELECT status FROM recordings WHERE id = ?`, r.ID).Scan(&filled); err != nil {
				t.Fatal(err)
			}
			if want := (&Recording{State: state, Outcome: r.Outcome}).Status(); filled != string(want) {
				t.Errorf("migration 009 fills %s with %q, save with %q", state, filled, want)
			}
			tx.Rollback()
		}
	}
}
