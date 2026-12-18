package scheduler

import (
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"fibre-recorder/internal/recorder"
	"fibre-recorder/internal/store"
)

// Every step from every state: allowed or ErrState, and what it leaves in
// the row and in the history.
func TestTake(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(t.Context(), filepath.Join(dir, "fr.db"), filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	states := []State{StateScheduled, StateWaiting, StateRecording, StateEnding, StateJoining, StatePending, StateTidying, StateDone, StateDeleting}
	now := time.Date(2026, 12, 18, 20, 0, 0, 0, time.UTC)
	n := 0
	for s, def := range steps {
		for _, from := range states {
			n++
			id := "r" + string(rune('a'+n/26)) + string(rune('a'+n%26))
			r := &Recording{ID: id, Origin: Manual, Title: "T", State: from, Reasons: []recorder.Reason{recorder.Gaps},
				Start: now, End: now.Add(time.Hour), EffectiveStart: now, EffectiveEnd: now.Add(time.Hour), AskedAt: now, CreatedAt: now, UpdatedAt: now}
			if from == StatePending || from == StateTidying || from == StateDone {
				r.Outcome = recorder.Partial // it showed it already
			}
			tx, err := st.DB().BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := insert(t.Context(), tx, r); err != nil {
				t.Fatal(err)
			}
			err = r.take(t.Context(), tx, now, move{step: s, outcome: recorder.Completed, detail: map[string]any{"x": 1}})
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
			got, err := load(t.Context(), tx, now, id)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != def.to {
				t.Errorf("%s while %s: stored %s, want %s", s, from, got.State, def.to)
			}
			_, showed := statusOf[from]
			_, shows := statusOf[def.to]
			concludes := showed && !shows
			wantOutcome := r.Outcome
			switch {
			case def.ends != "":
				wantOutcome = def.ends
			case s == stepCapture:
				wantOutcome = recorder.Completed
			}
			if got.Outcome != wantOutcome {
				t.Errorf("%s while %s: outcome %q, want %q", s, from, got.Outcome, wantOutcome)
			}
			if finished := got.FinishedAt.Equal(now); finished != (concludes || def.ends != "") {
				t.Errorf("%s while %s: finished at %v", s, from, got.FinishedAt)
			}
			var want []string
			if concludes && def.ends == "" {
				want = append(want, `finished {"reasons":["gaps"]}`)
			}
			if def.entry != "" {
				want = append(want, string(def.entry)+` {"x":1}`)
			}
			if got := history(t, tx, id); strings.Join(got, "; ") != strings.Join(want, "; ") {
				t.Errorf("%s while %s: history %q, want %q", s, from, got, want)
			}
			tx.Rollback()
		}
	}
}

func history(t *testing.T, tx *sql.Tx, id string) (out []string) {
	t.Helper()
	rows, err := tx.QueryContext(t.Context(), `SELECT kind, coalesce(detail, '') FROM recording_events WHERE recording_id = ? ORDER BY rowid`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind, detail string
		if err := rows.Scan(&kind, &detail); err != nil {
			t.Fatal(err)
		}
		out = append(out, strings.TrimSpace(kind+" "+detail))
	}
	return out
}

// listedStatus says in SQL what lapse and Status say in Go.
func TestListedStatus(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(t.Context(), filepath.Join(dir, "fr.db"), filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 12, 18, 20, 0, 0, 0, time.UTC)
	n := 0
	for _, state := range []State{StateScheduled, StateWaiting, StateRecording, StateEnding, StateJoining, StatePending, StateTidying, StateDone, StateDeleting} {
		for _, end := range []time.Time{now.Add(-time.Second), now, now.Add(time.Second)} {
			n++
			r := &Recording{ID: "s" + string(rune('a'+n)), Origin: Manual, Title: "T", State: state, Outcome: recorder.Partial,
				Start: now, End: end, EffectiveStart: now.Add(-time.Hour), EffectiveEnd: end, AskedAt: now, CreatedAt: now, UpdatedAt: now}
			tx, _ := st.DB().BeginTx(t.Context(), nil)
			if err := insert(t.Context(), tx, r); err != nil {
				t.Fatal(err)
			}
			var inSQL string
			if err := tx.QueryRowContext(t.Context(), `SELECT `+listedStatus+` FROM recordings r WHERE id = ?`, store.Time(now), r.ID).Scan(&inSQL); err != nil {
				t.Fatal(err)
			}
			got, err := load(t.Context(), tx, now, r.ID)
			if err != nil {
				t.Fatal(err)
			}
			if inGo := got.Status(); string(inGo) != inSQL {
				t.Errorf("%s, end %v: SQL says %s, Go %s", state, end.Sub(now), inSQL, inGo)
			}
			tx.Rollback()
		}
	}
}
