package scheduler

import (
	"fmt"
	"slices"
	"testing"

	"fibre-recorder/internal/config"
)

func TestFeed(t *testing.T) {
	cfg := config.Defaults("linux", "")
	s := &Scheduler{Options: Options{Config: func() *config.Config { return &cfg }}, proj: newProjection()}
	f := s.proj.feed
	none := func() []string { return nil }
	f.note(1, "old", none)             // before it opens: no change
	_, now, ok := s.changed("ada", "") // opens it
	if ok {
		t.Errorf("no id: ok")
	}
	mark := func(seq int) string { return fmt.Sprintf("%s.%d", f.era, seq) }
	if now != mark(1) {
		t.Errorf("%q, want %q", now, mark(1))
	}
	woken := s.Changed()
	f.note(2, "a", func() []string { return []string{"ada"} })
	f.note(3, "", none) // about a device
	f.note(4, "b", func() []string { return []string{"ben"} })
	f.note(5, "a", func() []string { return []string{"ada", "ben"} })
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
	check("ada", 1, "b", "a") // by their newest change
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
	f.note(6, "a", func() []string { return []string{"ada"} })
	f.note(7, "b", func() []string { return []string{"ben"} })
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
		f.note(uint64(8+i), fmt.Sprint(i), none)
	}
	if _, _, ok := s.changed("admin", mark(6)); ok { // 7 was dropped
		t.Error("before a dropped change: ok")
	}
	if ids, _, ok := s.changed("admin", mark(7)); !ok || len(ids) != feedSize {
		t.Errorf("%d, %v", len(ids), ok)
	}
}
