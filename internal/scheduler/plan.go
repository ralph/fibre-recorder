package scheduler

import (
	"cmp"
	"slices"
	"time"
)

// preflight is how long before its start a recording connects, and how long
// a connection needs to be free before that.
const preflight = 30 * time.Second

// occupies reports whether a recording has a claim to its time.
func (r *Recording) occupies(now time.Time) bool {
	return r.Status == StatusScheduled || r.Status == StatusRecording && r.StoppedAt.IsZero() && now.Before(r.EffectiveEnd)
}

// wants is the window with all of the padding.
func (r *Recording) wants() (from, to time.Time) {
	from = r.Start.Add(-r.PaddingBefore)
	if from.Before(r.AskedAt) { // padding from before anybody asked isn't missing
		from = earlier(r.Start, r.AskedAt)
	}
	return from, r.End.Add(r.PaddingAfter)
}

// connects is when a recording opens its stream.
func (r *Recording) connects() time.Time {
	if r.Status == StatusRecording || r.Origin == Now {
		return r.EffectiveStart
	}
	return r.EffectiveStart.Add(-preflight)
}

// plan works out when each recording starts and ends. If more of them
// overlap than limit or their playlist's connections allow, but only through
// their padding, the earlier one ends for the later one: at that one's
// start, less the preflight. The later one goes without its padding before.
//
// For a recording that has no place even so, blocked lists those in its way.
// It goes without its padding before, which could only take somebody's
// place, and the others go on as if it weren't there.
func plan(recs []*Recording, limit int, now time.Time) (blocked map[string][]*Recording) {
	blocked = map[string][]*Recording{}
	order := slices.DeleteFunc(slices.Clone(recs), func(r *Recording) bool { return !r.occupies(now) })
	slices.SortFunc(order, func(a, b *Recording) int {
		// What runs, runs.
		if a, b := a.Status == StatusRecording, b.Status == StatusRecording; a != b {
			if a {
				return -1
			}
			return 1
		}
		return byStart(a, b)
	})
	var placed []*Recording
next:
	for _, r := range order {
		from, to := r.wants()
		r.rival = ""
		r.EffectiveEnd = to
		if r.Status == StatusRecording {
			placed = append(placed, r)
			continue
		}
		if from.Before(now) { // padding that was given up isn't missing
			from = later(from, earlier(r.EffectiveStart, r.Start))
		}
		r.EffectiveStart = from
		// The others start later, so what ends before this one's padding is
		// in nobody's way any more.
		placed = slices.DeleteFunc(placed, func(o *Recording) bool { return !o.EffectiveEnd.After(r.Start.Add(-MaxPadding - preflight)) })
		begin := later(r.Start, now) // one that is late takes what it can get

		// Those that overlap with r, and how many of them are too many.
		busy := func(playlist bool) (all, yield []*Recording, over int) {
			max := limit
			if playlist {
				max = r.limit
				if max == 0 {
					return nil, nil, 0
				}
			}
			at := later(r.connects(), now)
			for _, o := range placed {
				if (!playlist || o.playlist == r.playlist) && o.EffectiveEnd.After(at) && o.connects().Before(r.EffectiveEnd) {
					all = append(all, o)
					if !o.End.After(begin) {
						yield = append(yield, o)
					}
				}
			}
			slices.SortStableFunc(yield, func(a, b *Recording) int { return a.EffectiveEnd.Compare(b.EffectiveEnd) })
			return all, yield, len(all) + 1 - max
		}
		for _, playlist := range []bool{true, false} {
			if all, yield, over := busy(playlist); over > len(yield) {
				blocked[r.ID] = all
				r.EffectiveStart = later(r.EffectiveStart, r.Start)
				continue next
			}
		}
		for _, playlist := range []bool{true, false} {
			_, yield, over := busy(playlist)
			for _, o := range yield[:max(0, over)] {
				if handover := later(begin.Add(-preflight), now); o.EffectiveEnd.After(handover) {
					o.EffectiveEnd, o.rival = handover, r.ID
				}
				if start := earlier(o.EffectiveEnd.Add(preflight), begin); start.After(r.EffectiveStart) && !r.Start.Before(now) {
					r.EffectiveStart, r.rival = start, o.ID
				}
			}
		}
		placed = append(placed, r)
	}
	return blocked
}

func byStart(a, b *Recording) int {
	return cmp.Or(a.Start.Compare(b.Start), cmp.Compare(a.ID, b.ID))
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
