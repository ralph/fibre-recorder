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

// feed is which recordings and series changed lately, for the event channel (decision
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

// subject is what changed: a recording or a series.
type subject struct {
	id     string
	series bool
}

type change struct {
	seq uint64
	subject
	people []string // whose it was before or after
}

func newFeed() *feed { return &feed{wake: make(chan struct{})} }

// note takes what a commit changed, and whose it was before or after.
func (f *feed) note(what subject, people []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pos++
	if !f.open {
		return
	}
	f.changes = append(f.changes, change{f.pos, what, people})
	if len(f.changes) > feedSize {
		f.from = f.changes[0].seq
		f.changes = f.changes[1:] // append copies it now and then
	}
	close(f.wake)
	f.wake = make(chan struct{})
}

// Shown is a recording or a series that changed: as somebody sees it now, or
// neither if it's gone for them.
type Shown struct {
	ID        string
	OfSeries  bool // it is, or was, a series
	Recording *Recording
	Series    *Series
}

// Changes returns the recordings and series that changed after the id after and that
// somebody may have seen meanwhile, oldest change first, and the id they're
// as new as: the era and a count of changes. With ok false, the feed can't
// tell, as after is from another era, too old, from the future or no id;
// upTo is where it is now.
func (s *Scheduler) Changes(ctx context.Context, by, after string) (changes []Shown, upTo string, ok bool, err error) {
	all, upTo, ok := s.changed(by, after)
	now := s.now()
	for _, what := range all {
		shown := Shown{ID: what.id, OfSeries: what.series}
		if what.series {
			shown.Series, err = s.loadSeries(ctx, s.DB, by, what.id)
		} else if shown.Recording, err = s.loadFor(ctx, s.DB, now, by, what.id); err == nil {
			shown.Recording = s.observe(shown.Recording)
		}
		if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrNoSeries) {
			return nil, "", false, err
		}
		changes = append(changes, shown)
	}
	return changes, upTo, ok, nil
}

// changed returns what Changes has to load.
func (s *Scheduler) changed(by, mark string) (what []subject, upTo string, ok bool) {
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
	bySubject := map[subject]seen{}
	for i, c := range since {
		bySubject[c.subject] = seen{i, bySubject[c.subject].theirs || all || slices.Contains(c.people, by)}
	}
	for i, c := range since {
		if v := bySubject[c.subject]; v.last == i && v.theirs {
			what = append(what, c.subject)
		}
	}
	return what, upTo, true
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
	if f.open && separate != f.separate {
		f.reset(separate)
	}
}

// PlaylistGone tells the event channel that a playlist was deleted: its
// series are gone, too, and its recordings have lost their channel. Every
// client gets a reset.
func (s *Scheduler) PlaylistGone() {
	separate := s.Config().Recording.Separate
	f := s.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.open {
		f.reset(separate)
	}
}

// reset begins a new era. It's called with the lock.
func (f *feed) reset(separate bool) {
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

// pending are the recordings and series that a transaction has changed so far, and
// whose they were, until it ends. It's keyed by the transaction, as the
// functions that write take only that.
var pending sync.Map // *sql.Tx → *touched

type touched struct {
	all    []subject // in the order of their first change
	people map[subject][]string
}

// touch tells the feed, once tx commits, that a recording has changed in
// a way its clients see. Those it's for are read now, too: call it before
// somebody leaves it or it's deleted, and after somebody joins.
func touch(ctx context.Context, tx *sql.Tx, id string) error {
	return touchOne(ctx, tx, subject{id: id}, `SELECT person_id FROM recording_people WHERE recording_id = ?`)
}

// touchBooking is touch, also for the series that have the recording ahead:
// they show how many there are, and when the next starts. Call it while they
// have it.
func touchBooking(ctx context.Context, tx *sql.Tx, id string) error {
	if err := touch(ctx, tx, id); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT series_id FROM series_episodes WHERE recording_id = ? AND state = 'planned'`, id)
	booked, err := store.Strings(rows, err)
	if err != nil {
		return err
	}
	for _, id := range booked {
		if err := touchSeries(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

// touchSeries is touch for a series.
func touchSeries(ctx context.Context, tx *sql.Tx, id string) error {
	return touchOne(ctx, tx, subject{id: id, series: true}, `SELECT person_id FROM series_people WHERE series_id = ?`)
}

// touchAllOf is touchSeries, also for all its recordings: they show its title.
func touchAllOf(ctx context.Context, tx *sql.Tx, id string) error {
	if err := touchSeries(ctx, tx, id); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT recording_id FROM series_episodes WHERE series_id = ? AND recording_id IS NOT NULL`, id)
	recordings, err := store.Strings(rows, err)
	if err != nil {
		return err
	}
	for _, id := range recordings {
		if err := touch(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

func touchOne(ctx context.Context, tx *sql.Tx, what subject, whose string) error {
	v, ok := pending.Load(tx)
	if !ok {
		return nil // not one of the scheduler's
	}
	t := v.(*touched)
	rows, err := tx.QueryContext(ctx, whose, what.id)
	people, err := store.Strings(rows, err)
	if err != nil {
		return err
	}
	if !slices.Contains(t.all, what) {
		t.all = append(t.all, what)
	}
	for _, p := range people {
		if !slices.Contains(t.people[what], p) {
			t.people[what] = append(t.people[what], p)
		}
	}
	return nil
}
