package scheduler

import (
	"bytes"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"fibre-recorder/internal/events"
)

// keepKeys is how long an idempotency key counts.
const keepKeys = 24 * time.Hour

// projection is the recordings as their events add up (decision 46): what
// clients read, and what a unit copies to decide on. Only the follower
// changes it, through apply.
type projection struct {
	mu      sync.RWMutex
	recs    map[string]*Recording
	history map[string][]Event // what clients see of it, oldest first
	keys    map[key]booking
	// gone are the recordings that are deleted, but still on the stream.
	gone map[string]bool
	feed *feed
}

// key is somebody's idempotency key.
type key struct{ person, key string }

// booking is what a key was used for.
type booking struct {
	print []byte
	id    string
	at    time.Time
}

func newProjection() *projection {
	return &projection{recs: map[string]*Recording{}, history: map[string][]Event{}, keys: map[key]booking{}, gone: map[string]bool{}, feed: newFeed()}
}

// apply takes over a commit. Events about what it doesn't know, a recording
// that is gone, are left out.
func (p *projection) apply(c events.Commit) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	// For the feed: which recording changed (a commit is about one thing,
	// events.Commit.check), and whose it was before or after, so that
	// somebody who leaves it hears that too. Under p.mu, so that who reads
	// a change sees it.
	changed := ""
	if c.Events[0].Topic == topic {
		changed = c.Events[0].ID
	}
	var before []string
	if r := p.recs[changed]; r != nil {
		before = slices.Clone(r.people)
	}
	for _, ev := range c.Events {
		if ev.Topic != topic {
			continue
		}
		e, err := decode(ev.Kind, ev.Data)
		if err != nil {
			return err
		}
		r := p.recs[ev.ID]
		switch e := e.(type) {
		case booked:
			r = &Recording{ID: ev.ID}
			p.recs[ev.ID] = r
			p.remember(e.By, e.Key, e.Fingerprint, ev.ID, c.At)
		case wanted:
			if r != nil {
				p.remember(e.By, e.Key, e.Fingerprint, ev.ID, c.At)
			}
		case deleted:
			delete(p.recs, ev.ID)
			delete(p.history, ev.ID)
			maps.DeleteFunc(p.keys, func(_ key, b booking) bool { return b.id == ev.ID })
			p.gone[ev.ID] = true
			continue
		}
		if r == nil {
			continue
		}
		if seen := take(r, e, c.At); seen != nil {
			p.history[ev.ID] = append(p.history[ev.ID], *seen)
		}
	}
	p.feed.note(c.Seq, changed, func() []string {
		who := before
		if r := p.recs[changed]; r != nil {
			for _, person := range r.people {
				if !slices.Contains(who, person) {
					who = append(who, person)
				}
			}
		}
		return who
	})
	return nil
}

// remember notes an idempotency key, and forgets those that don't count any
// more.
func (p *projection) remember(person, k string, print []byte, id string, at time.Time) {
	maps.DeleteFunc(p.keys, func(_ key, b booking) bool { return b.at.Before(at.Add(-keepKeys)) })
	if k != "" {
		p.keys[key{person, k}] = booking{print, id, at}
	}
}

// known returns the recording that somebody booked with a key, "" if the key
// is new. ErrKeyReused: it was used for another booking.
func (p *projection) known(person, k string, print []byte, now time.Time) (string, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	b, ok := p.keys[key{person, k}]
	if !ok || b.at.Before(now.Add(-keepKeys)) {
		return "", nil
	}
	if !bytes.Equal(b.print, print) {
		return "", ErrKeyReused
	}
	return b.id, nil
}

// get returns a copy of a recording, or nil.
func (p *projection) get(id string) *Recording {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if r := p.recs[id]; r != nil {
		return r.clone()
	}
	return nil
}

// list returns copies of the first limit recordings that match, in the
// order they were booked; with a limit below 0, all of them. match mustn't
// change them.
func (p *projection) list(match func(r *Recording) bool, limit int) []*Recording {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var rs []*Recording
	for _, r := range p.recs {
		if match(r) {
			rs = append(rs, r)
		}
	}
	slices.SortFunc(rs, func(a, b *Recording) int { return strings.Compare(a.ID, b.ID) })
	if limit >= 0 && len(rs) > limit {
		rs = rs[:limit]
	}
	for i, r := range rs {
		rs[i] = r.clone()
	}
	return rs
}

// open returns copies of the recordings with something left to do.
func (p *projection) open() []*Recording {
	return p.list(func(r *Recording) bool { return r.State != StateDone }, -1)
}

// events returns what clients see of a recording's history.
func (p *projection) events(id string) []Event {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return slices.Clone(p.history[id])
}

// deleted returns the recordings that are still to be purged from the
// stream.
func (p *projection) deleted() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return slices.Sorted(maps.Keys(p.gone))
}

// purged notes that a recording is gone from the stream, too.
func (p *projection) purged(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.gone, id)
}
