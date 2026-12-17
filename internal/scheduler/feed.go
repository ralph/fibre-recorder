package scheduler

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
)

// feedSize is how many changes the event channel remembers (decision 48c).
const feedSize = 1024

// feed is which recordings changed lately, by stream position, for the
// event channel (decision 48).
type feed struct {
	mu sync.Mutex
	// open is set by the first Changes: what came before, as the stream was
	// read at the start, isn't a change, and every id a client got is from
	// later. One from before is from before a restart, and gets a reset.
	open    bool
	pos     uint64   // the last commit applied, whatever it was about
	from    uint64   // every change after this one is in changes
	changes []change // by seq, at most feedSize
	wake    chan struct{}
}

type change struct {
	seq    uint64
	id     string
	people []string // whose it was before or after
}

func newFeed() *feed { return &feed{wake: make(chan struct{})} }

// note takes a commit: its position, and the recording it changed ("" for
// one about something else) and whose it was, while the feed is open.
func (f *feed) note(seq uint64, id string, people func() []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pos = seq
	if !f.open || id == "" {
		return
	}
	f.changes = append(f.changes, change{seq, id, people()})
	if len(f.changes) > feedSize {
		f.from = f.changes[0].seq
		f.changes = f.changes[1:] // append copies it now and then
	}
	close(f.wake)
	f.wake = make(chan struct{})
}

// Shown is a recording that changed: as somebody sees it now, or nil if
// it's gone for them.
type Shown struct {
	ID        string
	Recording *Recording
}

// Changes returns the recordings that changed after the stream position
// after and that somebody may have seen meanwhile, oldest change first, and
// the position they're as new as. With ok false, the feed can't tell, as
// after is from before it opened, too old, or from the future; upTo is
// where it is now.
func (s *Scheduler) Changes(ctx context.Context, by string, after uint64) (changes []Shown, upTo uint64, ok bool, err error) {
	ids, upTo, ok := s.changed(by, after)
	now := s.now()
	for _, id := range ids {
		r, err := s.loadFor(ctx, now, by, id)
		switch {
		case errors.Is(err, ErrNotFound):
			changes = append(changes, Shown{ID: id})
		case err != nil:
			return nil, 0, false, err
		default:
			changes = append(changes, Shown{id, s.observe(r)})
		}
	}
	return changes, upTo, ok, nil
}

// changed returns the ids for Changes.
func (s *Scheduler) changed(by string, after uint64) (ids []string, upTo uint64, ok bool) {
	all := !s.separate(by)
	f := s.proj.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.open {
		f.open, f.from = true, f.pos
	}
	if after < f.from || after > f.pos {
		return nil, f.pos, false
	}
	first, _ := slices.BinarySearchFunc(f.changes, after+1, func(c change, seq uint64) int { return cmp.Compare(c.seq, seq) })
	since := f.changes[first:]
	type seen struct {
		last   int  // its newest change
		theirs bool // whether it was theirs at a change
	}
	byID := map[string]seen{}
	for i, c := range since {
		byID[c.id] = seen{i, byID[c.id].theirs || all || slices.Contains(c.people, by)}
	}
	for i, c := range since {
		if v := byID[c.id]; v.last == i && v.theirs {
			ids = append(ids, c.id)
		}
	}
	return ids, f.pos, true
}

// Changed is closed at the next change.
func (s *Scheduler) Changed() <-chan struct{} {
	f := s.proj.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.wake
}
