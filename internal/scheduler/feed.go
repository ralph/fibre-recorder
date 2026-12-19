package scheduler

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/ralph/fibre-recorder/internal/store"
)

// feedSize is how many changes the event channel remembers (decision 48c).
const feedSize = 1024

// feed is which recordings changed lately, for the event channel (decision
// 48). It's only in memory: a restart is a new era, and clients load the
// list again, so nothing about it needs to be written (decision 49).
type feed struct {
	mu sync.Mutex
	// open is set by the first Changes: until a client asks, there's
	// nobody to tell, and nothing is kept.
	open bool
	// era names this run of the server, and how it decides who sees what:
	// an id from another era gets a reset.
	era      string
	separate bool     // recording.separate, when the era began
	pos      uint64   // counts the changes
	from     uint64   // every change after this one is in changes
	changes  []change // by seq, at most feedSize
	wake     chan struct{}
}

type change struct {
	seq    uint64
	id     string
	people []string // whose it was before or after
}

func newFeed() *feed { return &feed{wake: make(chan struct{})} }

// note takes a recording that a commit changed, and whose it was before or
// after.
func (f *feed) note(id string, people []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pos++
	if !f.open {
		return
	}
	f.changes = append(f.changes, change{f.pos, id, people})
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

// Changes returns the recordings that changed after the id after and that
// somebody may have seen meanwhile, oldest change first, and the id they're
// as new as: the era and a count of changes. With ok false, the feed can't
// tell, as after is from another era, too old, from the future or no id;
// upTo is where it is now.
func (s *Scheduler) Changes(ctx context.Context, by, after string) (changes []Shown, upTo string, ok bool, err error) {
	ids, upTo, ok := s.changed(by, after)
	now := s.now()
	for _, id := range ids {
		r, err := s.loadFor(ctx, s.DB, now, by, id)
		switch {
		case errors.Is(err, ErrNotFound):
			changes = append(changes, Shown{ID: id})
		case err != nil:
			return nil, "", false, err
		default:
			changes = append(changes, Shown{id, s.observe(r)})
		}
	}
	return changes, upTo, ok, nil
}

// changed returns the recordings' ids for Changes.
func (s *Scheduler) changed(by, mark string) (ids []string, upTo string, ok bool) {
	separate := s.Config().Recording.Separate
	all := !s.separate(by)
	f := s.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.open || separate != f.separate {
		// A new era: from now on, or who sees what changed with a reload.
		f.open, f.from, f.separate, f.era = true, f.pos, separate, newEra()
	}
	upTo = f.era + "." + strconv.FormatUint(f.pos, 10)
	era, pos, _ := strings.Cut(mark, ".")
	after, err := strconv.ParseUint(pos, 10, 64)
	if era != f.era || err != nil || after < f.from || after > f.pos {
		return nil, upTo, false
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
	return ids, upTo, true
}

// newEra names an era: 48 random bits.
func newEra() string {
	var b [6]byte
	rand.Read(b[:])
	return fmt.Sprintf("%x", b)
}

// Reconfigured tells the event channel that the settings were reloaded. If
// who sees what has changed, a new era begins, and every client gets a
// reset: also if it changes back before anybody asks.
func (s *Scheduler) Reconfigured() {
	separate := s.Config().Recording.Separate
	f := s.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.open || separate == f.separate {
		return
	}
	f.from, f.separate, f.era = f.pos, separate, newEra()
	close(f.wake)
	f.wake = make(chan struct{})
}

// Changed is closed at the next change.
func (s *Scheduler) Changed() <-chan struct{} {
	f := s.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.wake
}

// pending are the recordings that a transaction has changed so far, and
// whose they were, until it ends. It's keyed by the transaction, as the
// functions that write take only that.
var pending sync.Map // *sql.Tx → *touched

type touched struct {
	ids    []string // in the order of their first change
	people map[string][]string
}

// touch tells the feed, once tx commits, that a recording has changed in
// a way its clients see. Those it's for are read now, too: call it before
// somebody leaves it or it's deleted, and after somebody joins.
func touch(ctx context.Context, tx *sql.Tx, id string) error {
	v, ok := pending.Load(tx)
	if !ok {
		return nil // not one of the scheduler's
	}
	t := v.(*touched)
	rows, err := tx.QueryContext(ctx, `SELECT person_id FROM recording_people WHERE recording_id = ?`, id)
	people, err := store.Collect(rows, err, func(row store.Scanner) (p string, err error) { err = row.Scan(&p); return p, err })
	if err != nil {
		return err
	}
	if !slices.Contains(t.ids, id) {
		t.ids = append(t.ids, id)
	}
	for _, p := range people {
		if !slices.Contains(t.people[id], p) {
			t.people[id] = append(t.people[id], p)
		}
	}
	return nil
}
