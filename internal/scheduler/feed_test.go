package scheduler

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ralph/fibre-recorder/internal/auth"
	"github.com/ralph/fibre-recorder/internal/config"
	"github.com/ralph/fibre-recorder/internal/series"
)

func TestFeed(t *testing.T) {
	cfg := config.Defaults("linux", "")
	s := &Scheduler{Options: Options{Config: func() *config.Config { return &cfg }}, feed: newFeed()}
	f := s.feed
	f.note(subject{id: "old"}, nil)    // before it opens: no change
	_, now, ok := s.changed("ada", "") // opens it
	if ok {
		t.Errorf("no id: ok")
	}
	mark := func(seq int) string { return fmt.Sprintf("%s.%d", f.era, seq) }
	if now != mark(1) {
		t.Errorf("%q, want %q", now, mark(1))
	}
	woken := s.Changed()
	f.note(subject{id: "a"}, []string{"ada"})
	f.note(subject{id: "c"}, nil) // nobody's
	f.note(subject{id: "b"}, []string{"ben"})
	f.note(subject{id: "a"}, []string{"ada", "ben"})
	select {
	case <-woken:
	default:
		t.Error("Changed wasn't closed")
	}
	check := func(by string, after int, want ...string) {
		t.Helper()
		what, upTo, ok := s.changed(by, mark(after))
		ids := idsOf(what)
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
	f.note(subject{id: "a"}, []string{"ada"})
	f.note(subject{id: "b"}, []string{"ben"})
	check2 := func(by string, want ...string) {
		t.Helper()
		if what, _, ok := s.changed(by, mark(5)); !ok || !slices.Equal(idsOf(what), want) {
			t.Errorf("%s: %v, %v; want %v", by, what, ok, want)
		}
	}
	check2("ada", "a") // b was never hers
	check2("ben", "b")
	check2("admin", "a", "b")

	// A reload that changes who sees what starts an era at once, even if
	// it's changed back before anybody asks.
	_, before, _ := s.changed("ada", mark(5))
	woken = s.Changed()
	cfg.Recording.Separate = false
	s.Reconfigured()
	cfg.Recording.Separate = true
	if _, _, ok := s.changed("ada", before); ok {
		t.Error("an id from before a reload: ok")
	}
	select {
	case <-woken:
	default:
		t.Error("a reload didn't wake the channels")
	}
	s.Reconfigured() // separate as the era has it: nothing changes

	// Too many: the oldest can't be told any more.
	for i := range feedSize {
		f.note(subject{id: fmt.Sprint(i)}, nil)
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
		if !b.s.update(b.Context(), r, func(context.Context, *sql.Tx, time.Time) error {
			r.Bytes, r.Duration = 1000, time.Second
			return nil
		}) {
			b.Fatal("not updated")
		}
		if shown, upTo, _, _ := b.s.Changes(b.Context(), auth.Admin, mark); len(shown) != 0 || upTo != mark {
			b.Errorf("progress: %+v, %s", shown, upTo)
		}
		restarted := New(b.s.Options)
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

// Booking a programme one has booked already changes nothing, and tells
// nobody.
func TestFeedRepeatBooking(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 20:15 21:45 Film")
		b.book("One 20:15 Film")
		_, mark, _ := b.s.changed(auth.Admin, "")
		r, created := b.books(auth.Admin, Request{ChannelID: b.channels["One"], Programme: &ProgrammeRef{b.at("20:15"), "Film"}})
		if created {
			b.Fatalf("booked again: %+v", r)
		}
		if shown, upTo, _, _ := b.s.Changes(b.Context(), auth.Admin, mark); len(shown) != 0 || upTo != mark {
			b.Errorf("%+v, %s", shown, upTo)
		}
	})
}

func idsOf(all []subject) (ids []string) {
	for _, what := range all {
		ids = append(ids, what.id)
	}
	return ids
}

// A series reaches the feed when it's made, changed or ended, and when it
// books: it shows what is next.
func TestFeedFromSeries(t *testing.T) {
	onBench(t, func(b *bench) {
		ada, ben := b.person("ada"), b.person("ben")
		b.set(func(c *config.Recording) { c.Separate = true })
		b.guide(sitcom...)
		_, mark, _ := b.s.changed(ada, "")
		var of []SeriesOf // what its changed recordings say
		next := func(what string) (found *Series) {
			t.Helper()
			synctest.Wait()
			if shown, _, ok, err := b.s.Changes(b.Context(), ben, mark); err != nil || !ok || len(shown) != 0 {
				t.Errorf("%s: Ben gets %+v, %v, %v", what, shown, ok, err)
			}
			shown, upTo, ok, err := b.s.Changes(b.Context(), ada, mark)
			if err != nil || !ok {
				t.Fatal(ok, err)
			}
			mark = upTo
			n := 0
			of = nil
			for _, c := range shown {
				if c.OfSeries {
					n++
					found = c.Series
				} else if c.Recording != nil {
					of = append(of, c.Recording.Series...)
				}
			}
			if n != 1 {
				t.Errorf("%s: %d series in %+v", what, n, shown)
			}
			return found
		}
		r := b.wants(ada, "One 18:30 Sitcom")
		if got := next("made"); got == nil || got.Scheduled != 2 || !got.NextStart.Equal(b.at("18:30")) {
			t.Errorf("made: %+v", got)
		}
		b.next("one 18:45 19:15 Sitcom#S01E01", "one 19:30 20:00 Sitcom#S01E02")
		if got := next("moved"); got == nil || !got.NextStart.Equal(b.at("18:45")) {
			t.Errorf("moved: %+v", got)
		}
		if _, err := b.s.Delete(b.Context(), ada, b.only("18:45").ID); err != nil {
			t.Fatal(err)
		}
		if got := next("deleted"); got == nil || got.Scheduled != 1 || !got.NextStart.Equal(b.at("19:30")) {
			t.Errorf("deleted: %+v", got)
		}
		// How the recording goes is nothing to the series.
		if _, err := b.s.Update(b.Context(), ada, b.only("19:30").ID, Change{PaddingAfter: new(20 * time.Minute)}); err != nil {
			t.Fatal(err)
		}
		if shown, upTo, _, err := b.s.Changes(b.Context(), ada, mark); err != nil || len(shown) != 1 || shown[0].Recording == nil {
			t.Errorf("padding: %+v, %v", shown, err)
		} else {
			mark = upTo
		}
		title := "Mine"
		if _, err := b.s.UpdateSeries(b.Context(), ada, r.ID, SeriesChange{Title: &title}); err != nil {
			t.Fatal(err)
		}
		if got := next("changed"); got == nil || got.Title != title {
			t.Errorf("changed: %+v", got)
		}
		if len(of) != 1 || of[0].Title != title {
			t.Errorf("its recording is of %+v", of)
		}
		if err := b.s.DeleteSeries(b.Context(), ada, r.ID); err != nil {
			t.Fatal(err)
		}
		if got := next("ended"); got != nil {
			t.Errorf("ended: %+v", got)
		}
	})
}

// A rule that doesn't want a showing any more says so.
func TestFeedFromChangedRule(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide(sitcom...)
		r := b.wants(auth.Admin, "One 18:30 Sitcom")
		_, mark, _ := b.s.changed(auth.Admin, "")
		if _, err := b.s.UpdateSeries(b.Context(), auth.Admin, r.ID, SeriesChange{At: new(series.Clock(19*60 + 30))}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait() // it's deleted in the next pass
		shown, _, _, err := b.s.Changes(b.Context(), auth.Admin, mark)
		if err != nil {
			t.Fatal(err)
		}
		gone, now := 0, (*Series)(nil)
		for _, c := range shown {
			if c.OfSeries {
				now = c.Series
			} else if c.Recording == nil {
				gone++
			}
		}
		if gone != 1 || now == nil || now.Scheduled != 1 || !now.NextStart.Equal(b.at("19:30")) {
			t.Errorf("%+v, series %+v", shown, now)
		}
	})
}

// A channel's new name is news for its series.
func TestFeedFromRenamedChannel(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide(sitcom...)
		r := b.wants(auth.Admin, "One 18:30 Sitcom")
		synctest.Wait()
		_, mark, _ := b.s.changed(auth.Admin, "")
		if _, err := b.s.Writer.ExecContext(b.Context(), `UPDATE channels SET name = 'Uno' WHERE id = ?`, r.ChannelID); err != nil {
			t.Fatal(err)
		}
		time.Sleep(lookEvery)
		synctest.Wait()
		shown, _, _, err := b.s.Changes(b.Context(), auth.Admin, mark)
		if err != nil || len(shown) != 1 || shown[0].Series == nil || shown[0].Series.ChannelName != "Uno" {
			t.Errorf("%+v, %v", shown, err)
		}
	})
}

// A called off recording isn't the series' any more once its showing is
// booked again, and that's news, too.
func TestFeedFromBookedAgain(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide(sitcom...)
		r := b.wants(auth.Admin, "One 18:30 Sitcom")
		first := b.only("18:30")
		if _, err := b.s.Cancel(b.Context(), auth.Admin, first.ID); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if got := b.must(first); len(got.Series) != 1 {
			t.Errorf("called off, it's of %+v", got.Series)
		}
		_, mark, _ := b.s.changed(auth.Admin, "")
		if err := b.s.SetShowing(b.Context(), auth.Admin, r.ID, ProgrammeRef{b.at("18:30"), "Sitcom"}, true); err != nil {
			t.Fatal(err)
		}
		shown, _, _, err := b.s.Changes(b.Context(), auth.Admin, mark)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range shown {
			if c.ID == first.ID {
				if len(c.Recording.Series) != 0 {
					t.Errorf("it's still of %+v", c.Recording.Series)
				}
				return
			}
		}
		t.Errorf("nothing about the first one: %+v", shown)
	})
}
