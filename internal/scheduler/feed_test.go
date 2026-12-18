package scheduler

import (
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"time"

	"fibre-recorder/internal/auth"
	"fibre-recorder/internal/config"
)

func TestFeed(t *testing.T) {
	cfg := config.Defaults("linux", "")
	s := &Scheduler{Options: Options{Config: func() *config.Config { return &cfg }}, feed: newFeed()}
	f := s.feed
	f.note("old", nil)                 // before it opens: no change
	_, now, ok := s.changed("ada", "") // opens it
	if ok {
		t.Errorf("no id: ok")
	}
	mark := func(seq int) string { return fmt.Sprintf("%s.%d", f.era, seq) }
	if now != mark(1) {
		t.Errorf("%q, want %q", now, mark(1))
	}
	woken := s.Changed()
	f.note("a", []string{"ada"})
	f.note("c", nil) // nobody's
	f.note("b", []string{"ben"})
	f.note("a", []string{"ada", "ben"})
	select {
	case <-woken:
	default:
		t.Error("Changed wasn't closed")
	}
	check := func(by string, after int, want ...string) {
		t.Helper()
		ids, upTo, ok := s.changed(by, mark(after))
		if !ok || upTo != mark(5) || !slices.Equal(ids, want) {
			t.Errorf("%s after %d: %v, %s, %v; want %v", by, after, ids, upTo, ok, want)
		}
	}
	check("ada", 1, "c", "b", "a") // by their newest change
	check("ada", 4, "a")
	check("ada", 5)
	for _, after := range []string{mark(0), mark(6), "elsewhen.3", "3", "x"} {
		if _, _, ok := s.changed("ada", after); ok {
			t.Errorf("after %q: ok", after)
		}
	}

	// Who sees what changes with a reload: a new era.
	cfg.Recording.Separate = true
	old := mark(5)
	if _, _, ok := s.changed("ada", old); ok {
		t.Error("an id from before separate: ok")
	}
	f.note("a", []string{"ada"})
	f.note("b", []string{"ben"})
	check2 := func(by string, want ...string) {
		t.Helper()
		if ids, _, ok := s.changed(by, mark(5)); !ok || !slices.Equal(ids, want) {
			t.Errorf("%s: %v, %v; want %v", by, ids, ok, want)
		}
	}
	check2("ada", "a") // b was never hers
	check2("ben", "b")
	check2("admin", "a", "b")

	// Too many: the oldest can't be told any more.
	for i := range feedSize {
		f.note(fmt.Sprint(i), nil)
	}
	if _, _, ok := s.changed("admin", mark(6)); ok { // 7 was dropped
		t.Error("before a dropped change: ok")
	}
	if ids, _, ok := s.changed("admin", mark(7)); !ok || len(ids) != feedSize {
		t.Errorf("%d, %v", len(ids), ok)
	}
}

// What a booking changes reaches the feed once it's committed.
func TestFeedFromBookings(t *testing.T) {
	onBench(t, func(b *bench) {
		_, mark, _ := b.s.changed(auth.Admin, "")
		next := func(want Status) {
			b.Helper()
			shown, upTo, ok, err := b.s.Changes(b.Context(), auth.Admin, mark)
			if err != nil || !ok || len(shown) != 1 || shown[0].Recording == nil || shown[0].Recording.Status() != want || upTo == mark {
				b.Fatalf("%+v %v %s %v; want one %s", shown, ok, upTo, err, want)
			}
			mark = upTo
		}
		r := b.create(Request{ChannelID: b.channels["One"], Start: b.at("10:00"), End: b.at("11:00")})
		next(StatusScheduled)
		if _, err := b.s.Cancel(b.Context(), auth.Admin, r.ID); err != nil {
			b.Fatal(err)
		}
		next(Status(Cancelled))
		// A capture's progress alone isn't an event; a restart is a new era.
		if err := b.s.tx(b.Context(), func(tx *sql.Tx) error {
			got, err := load(b.Context(), tx, b.s.now(), r.ID)
			if err != nil {
				return err
			}
			got.Bytes, got.Duration = 1000, time.Second
			return save(b.Context(), tx, got, b.s.now())
		}); err != nil {
			b.Fatal(err)
		}
		if shown, upTo, _, _ := b.s.Changes(b.Context(), auth.Admin, mark); len(shown) != 0 || upTo != mark {
			b.Errorf("progress: %+v, %s", shown, upTo)
		}
		restarted := &Scheduler{Options: b.s.Options, feed: newFeed()}
		if _, _, ok := restarted.changed(auth.Admin, mark); ok {
			b.Error("an id from before a restart: ok")
		}
		if _, err := b.s.Cancel(b.Context(), auth.Admin, r.ID); err != nil { // changes nothing
			b.Fatal(err)
		}
		if shown, upTo, _, _ := b.s.Changes(b.Context(), auth.Admin, mark); len(shown) != 0 || upTo != mark {
			b.Errorf("a cancel that changed nothing: %+v, %s", shown, upTo)
		}
	})
}
