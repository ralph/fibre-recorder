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
	f.note(1, "old", nil) // before the start: no change
	if _, upTo, ok := s.Changes("ada", 0); ok || upTo != 1 {
		t.Errorf("before the start: %v, %v", upTo, ok)
	}
	s.StartFeed()
	woken := s.Changed()
	f.note(2, "a", []string{"ada"})
	f.note(3, "", nil) // about a device
	f.note(4, "b", []string{"ben"})
	f.note(5, "a", []string{"ada", "ben"})
	select {
	case <-woken:
	default:
		t.Error("Changed wasn't closed")
	}
	check := func(by string, after uint64, want ...string) {
		t.Helper()
		ids, upTo, ok := s.Changes(by, after)
		if !ok || upTo != 5 || !slices.Equal(ids, want) {
			t.Errorf("%s after %d: %v, %d, %v; want %v", by, after, ids, upTo, ok, want)
		}
	}
	check("ada", 1, "b", "a") // by their newest change
	check("ada", 4, "a")
	check("ada", 5)
	for _, after := range []uint64{0, 6} {
		if _, _, ok := s.Changes("ada", after); ok {
			t.Errorf("after %d: ok", after)
		}
	}
	cfg.Recording.Separate = true
	check("ada", 1, "a") // b was never hers
	check("ben", 1, "b", "a")
	check("admin", 1, "b", "a")

	// Too many: the oldest can't be told any more.
	for i := range feedSize {
		f.note(uint64(6+i), fmt.Sprint(i), nil)
	}
	if _, _, ok := s.Changes("admin", 4); ok { // 5 was dropped
		t.Error("before a dropped change: ok")
	}
	if ids, _, ok := s.Changes("admin", 5); !ok || len(ids) != feedSize {
		t.Errorf("%d, %v", len(ids), ok)
	}
}
