package scheduler

import (
	"slices"
	"sync"
)

// feedSize is how many changes the event channel remembers (decision 48c).
const feedSize = 1024

// feed is which recordings changed lately, by stream position, for the
// event channel (decision 48).
type feed struct {
	mu      sync.Mutex
	open    bool
	pos     uint64   // the last commit applied, whatever it was about
	from    uint64   // every change after this one is in changes
	changes []change // oldest first, at most feedSize
	wake    chan struct{}
}

type change struct {
	seq    uint64
	id     string
	people []string // whose it was then
}

func newFeed() *feed { return &feed{wake: make(chan struct{})} }

// note takes a commit: its position, and the recording it changed ("" for
// one about something else) and whose it was then.
func (f *feed) note(seq uint64, id string, people []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pos = seq
	if !f.open || id == "" {
		return
	}
	f.changes = append(f.changes, change{seq, id, people})
	if len(f.changes) > feedSize {
		f.from = f.changes[0].seq
		f.changes = slices.Delete(f.changes, 0, 1)
	}
	close(f.wake)
	f.wake = make(chan struct{})
}

// StartFeed has the recordings note their changes from now on, for Changes:
// once the stream has started (events.Writer.Start). What came before isn't a
// change: a client that knew it gets a reset (decision 48c).
func (s *Scheduler) StartFeed() {
	f := s.proj.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	f.open, f.from = true, f.pos
}

// Changes returns the recordings that changed after the stream position
// after and that somebody may have seen meanwhile, oldest change first, and
// the position they're as new as. One that they may not see now is gone for
// them. With ok false, the feed can't tell, as after is from before it
// started, too old, or from the future; upTo is where it is now.
func (s *Scheduler) Changes(by string, after uint64) (ids []string, upTo uint64, ok bool) {
	f := s.proj.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.open || after < f.from || after > f.pos {
		return nil, f.pos, false
	}
	all := !s.separate(by)
	last := map[string]int{}    // its newest change, by index
	theirs := map[string]bool{} // whether it was theirs at a change
	for i, c := range f.changes {
		if c.seq > after {
			last[c.id] = i
			theirs[c.id] = theirs[c.id] || all || slices.Contains(c.people, by)
		}
	}
	for i, c := range f.changes {
		if c.seq > after && last[c.id] == i && theirs[c.id] {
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
