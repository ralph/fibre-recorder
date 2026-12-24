package scheduler

import (
	"errors"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/auth"
	"github.com/ralph/fibre-recorder/internal/config"
)

// position is where somebody is in a recording.
func (b *bench) position(by string, r *Recording) time.Duration {
	b.Helper()
	at, err := b.s.Position(b.Context(), by, r.ID)
	if err != nil {
		b.Fatal(err)
	}
	return at
}

func (b *bench) positions() (n int) {
	b.Helper()
	if err := b.st.DB().QueryRow(`SELECT count(*) FROM recording_positions`).Scan(&n); err != nil {
		b.Fatal(err)
	}
	return n
}

func TestPosition(t *testing.T) {
	onBench(t, func(b *bench) {
		anna := b.stranger("Anna")
		r := b.create(Request{ChannelID: b.channels["One"], Now: true, Duration: time.Hour})
		set := func(by string, at time.Duration) error { return b.s.SetPosition(b.Context(), by, r.ID, at) }

		if at := b.position(anna, r); at != 0 {
			t.Errorf("not watched yet: %v", at)
		}
		// Also while it's still recording, and everybody has their own.
		if err := errors.Join(set(anna, 90*time.Second), set(anna, 125500*time.Millisecond), set(auth.Admin, time.Minute)); err != nil {
			t.Fatal(err)
		}
		if a, admin := b.position(anna, r), b.position(auth.Admin, r); a != 125500*time.Millisecond || admin != time.Minute {
			t.Errorf("Anna %v, admin %v", a, admin)
		}
		// Watched to the end.
		if err := set(anna, 0); err != nil || b.position(anna, r) != 0 || b.positions() != 1 {
			t.Errorf("%v, %v, %d left", err, b.position(anna, r), b.positions())
		}
		for _, at := range []time.Duration{-time.Second, maxPosition + time.Second} {
			if err := set(anna, at); !errors.Is(err, ErrInvalid) {
				t.Errorf("%v: %v", at, err)
			}
		}
		if err := b.s.SetPosition(b.Context(), anna, "nope", time.Minute); !errors.Is(err, ErrNotFound) {
			t.Error(err)
		}

		// It goes with the recording.
		if _, err := b.s.Cancel(b.Context(), auth.Admin, r.ID); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		if err := b.delete(r.ID); err != nil || b.positions() != 0 {
			t.Errorf("%v, %d left", err, b.positions())
		}
	})
}

func TestPositionOfScheduled(t *testing.T) {
	onBench(t, func(b *bench) {
		start := time.Now().Add(time.Hour)
		r := b.create(Request{ChannelID: b.channels["One"], Start: start, End: start.Add(time.Hour)})
		if err := b.s.SetPosition(b.Context(), auth.Admin, r.ID, time.Minute); !errors.Is(err, ErrState) {
			t.Error(err)
		}
	})
}

// With recording.separate, somebody else's recording isn't there, and who
// leaves theirs to others leaves no position behind.
func TestPositionSeparate(t *testing.T) {
	onBench(t, func(b *bench) {
		b.set(func(c *config.Recording) { c.Separate = true })
		anna, ben, carl := b.person("Anna"), b.person("Ben"), b.stranger("Carl")
		r, _ := b.books(anna, Request{ChannelID: b.channels["One"], Now: true, Duration: time.Hour})
		if _, err := b.st.DB().Exec(`INSERT INTO recording_people (recording_id, person_id) VALUES (?, ?)`, r.ID, ben); err != nil {
			t.Fatal(err)
		}
		for _, by := range []string{anna, ben} {
			if err := b.s.SetPosition(b.Context(), by, r.ID, time.Minute); err != nil {
				t.Fatal(err)
			}
		}
		if err := b.s.SetPosition(b.Context(), carl, r.ID, time.Minute); !errors.Is(err, ErrNotFound) {
			t.Error(err)
		}
		if _, err := b.s.Delete(b.Context(), anna, r.ID); err != nil {
			t.Fatal(err)
		}
		if a, other := b.position(anna, r), b.position(ben, r); a != 0 || other != time.Minute {
			t.Errorf("Anna %v, Ben %v", a, other)
		}
	})
}
