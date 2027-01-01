// Package series decides which showings of a show a rule records. It knows
// neither the database nor the clock: the same guide and the same past always
// give the same answer, for the scheduler and for a preview.
package series

import (
	"slices"
	"time"

	"github.com/ralph/fibre-recorder/internal/episode"
)

const (
	// near is how far from the rule's time a showing can start.
	near = 30 * time.Minute
	// evening is how far from its usual time an evening show that can't be
	// recognised still counts as new.
	evening = 90 * time.Minute
	// forget is how long a number without a season means the same episode.
	forget = 182 * 24 * time.Hour
	// daily is how far apart two showings on different days are that have the
	// same place in the day.
	daily = 5 * time.Minute
)

// Rule is what somebody wants to be recorded of a channel.
type Rule struct {
	Show    string // as episode.Read has it, or the beginning of a family
	Family  bool
	At      *Clock // nil: at any time
	Days    []time.Weekday
	Zone    *time.Location
	Evening *Clock // where an evening show had its place when the rule was made; only counts without At
	Repeats bool   // every showing, not every episode
}

// Clock is a time of day, in minutes.
type Clock int

// Showing is a programme of the guide.
type Showing struct {
	Title      string
	Start, End time.Time
	Repeat     bool // the title says so
	ID         episode.ID
}

// Past is a showing that the rule has dealt with.
type Past struct {
	Showing
	State State
	Ref   string // whatever tells the caller which it is
	// Open is a planned one that is decided on again, as the rule has
	// changed.
	Open bool
}

// State is what became of a showing.
type State string

const (
	Planned State = "planned" // booked, or running
	Had     State = "had"     // recorded as a whole, whether or not it's still there
	Missing State = "missing" // failed, partial, or others were in the way
	Skipped State = "skipped" // somebody doesn't want the episode, nor its repeats
)

// Reason says why a showing is recorded or isn't.
type Reason string

const (
	Record         Reason = "record"
	Repeat         Reason = "repeat"          // Of is the one it repeats, which may be a skipped one
	ProbablyRepeat Reason = "probably_repeat" // an evening show far from its time, and nothing tells the episode
	OtherTime      Reason = "other_time"
	WasSkipped     Reason = "skipped"
	InTheWay       Reason = "in_the_way"
)

// Decision is what to do with a showing.
type Decision struct {
	Showing
	Reason Reason
	Of     time.Time
	Ref    string // of the planned one that this is
}

// Shows says whether a title belongs to the rule.
func (r *Rule) Shows(title string) bool {
	first, _, _ := episode.Family(title)
	return r.Takes(episode.Read(episode.Programme{Title: title}).Show, first)
}

// Takes is Shows for a title that was read already: its show, and the
// beginning if it's like a family's.
func (r *Rule) Takes(show, family string) bool {
	return show == r.Show || r.Family && family == r.Show
}

// Evening is where an evening show has its place, or nil if a programme isn't
// one: it's long, and starts in these hours.
func Evening(start, end time.Time) *Clock {
	c := Clock(start.Hour()*60 + start.Minute())
	if c < 20*60 || c > 22*60+30 || end.Sub(start) < 40*time.Minute {
		return nil
	}
	return &c
}

// Decide goes through the showings ahead, which are of the rule's show and by
// start. seen are all that the guide has had lately, these included: they tell
// which texts name an episode. room says whether there's room for one.
func (r *Rule) Decide(ahead, seen []Showing, past []Past, room func(Showing) bool) []Decision {
	judge := judge(seen, r.Zone)
	type had struct {
		id    episode.ID
		start time.Time
	}
	var have []had
	for _, p := range past {
		if p.State != Missing && !p.Open {
			have = append(have, had{judge(p.ID), p.Start})
		}
	}
	out := make([]Decision, 0, len(ahead))
	for _, s := range ahead {
		d := Decision{Showing: s, Reason: Record}
		id := judge(s.ID)
		p := find(past, s)
		if p.State == Planned {
			d.Ref = p.Ref
		}
		if p.State == Had || p.State == Planned && !p.Open {
			out = append(out, d)
			continue
		}
		switch {
		case p.State == Skipped:
			d.Reason = WasSkipped
		case !r.InTime(s.Start):
			d.Reason = OtherTime
		case !r.Repeats:
			for _, h := range have {
				if repeats(h.id, id, s.Start.Sub(h.start).Abs()) {
					d.Reason, d.Of = Repeat, h.start
					break
				}
			}
			if d.Reason == Record && r.At == nil && r.Evening != nil && id == (episode.ID{}) && !r.at(s.Start, *r.Evening, evening, nil) {
				d.Reason = ProbablyRepeat
			}
		}
		if d.Reason == Record {
			if p.Open || room(s) {
				have = append(have, had{id, s.Start})
			} else {
				d.Reason = InTheWay
			}
		}
		out = append(out, d)
	}
	return out
}

// find returns what was dealt with and is s. The guide may have a programme
// twice, with two titles: what is planned or skipped is that for both.
func find(past []Past, s Showing) (found Past) {
	for _, p := range past {
		if p.State == Missing || !p.Start.Equal(s.Start) {
			continue
		}
		other := episode.Compare(p.ID, s.ID) == episode.Other
		if p.Title == s.Title && !(other && p.State == Skipped) { // with another number, it's not what was skipped
			return p
		}
		if found.State == "" && (p.State == Planned || p.State == Skipped) && !other {
			found = p
		}
	}
	return found
}

// InTime says whether the rule's time and days allow a start.
func (r *Rule) InTime(start time.Time) bool {
	return r.At == nil || r.at(start, *r.At, near, r.Days)
}

// at says whether t is at most off from a time of day, on one of the days. A
// show shortly after midnight can belong to the day before.
func (r *Rule) at(t time.Time, c Clock, off time.Duration, days []time.Weekday) bool {
	// What the clock on the wall shows: when the clocks go back, it shows some
	// times twice.
	t = t.In(r.Zone)
	y, m, d := t.Date()
	wall := time.Date(y, m, d, t.Hour(), t.Minute(), t.Second(), 0, time.UTC)
	for i := -1; i <= 1; i++ {
		on := time.Date(y, m, d+i, int(c)/60, int(c)%60, 0, 0, time.UTC)
		if wall.Sub(on).Abs() > off {
			continue
		}
		if len(days) == 0 {
			return true
		}
		if slices.Contains(days, on.Weekday()) {
			return true
		}
	}
	return false
}

// repeats says whether b is the episode a again. In doubt it isn't: one
// recording too many can be deleted, a missed one is gone.
func repeats(a, b episode.ID, apart time.Duration) bool {
	if apart > forget {
		a, b = a.Lasting(), b.Lasting()
	}
	if a.Text != "" && b.Text != "" && a.Text != b.Text && !(a.Seasoned() && a.Number == b.Number) && a.Name == "" && b.Name == "" {
		return false // a number alone can be another thing: "12" for part 1 of 2
	}
	return episode.Compare(a, b) == episode.Same
}

// judge returns what leaves out the texts that the guide uses for the show as
// a whole: as episode.Judge, and those at the same time on different days.
func judge(seen []Showing, zone *time.Location) func(episode.ID) episode.ID {
	all := make([]episode.Showing, len(seen))
	for i, s := range seen {
		all[i] = episode.Showing{ID: s.ID, Start: s.Start, End: s.End}
	}
	daily := func(text string, of func(episode.ID) string) bool {
		if text == "" {
			return false
		}
		var at []time.Time
		for _, s := range seen {
			if of(s.ID) != text {
				continue
			}
			for _, o := range at {
				if sameTime(o.In(zone), s.Start.In(zone)) {
					return true
				}
			}
			at = append(at, s.Start)
		}
		return false
	}
	known := map[episode.ID]episode.ID{}
	return func(id episode.ID) episode.ID {
		if j, ok := known[id]; ok {
			return j
		}
		j := episode.Judge(id, all)
		if daily(j.Name, func(i episode.ID) string { return i.Name }) && j.Number == "" {
			j.Name = ""
		}
		if daily(j.Text, func(i episode.ID) string { return i.Text }) {
			j.Text = ""
		}
		known[id] = j
		return j
	}
}

// sameTime says whether two showings on different days have the same place in
// the day.
func sameTime(a, b time.Time) bool {
	if a.YearDay() == b.YearDay() && a.Year() == b.Year() {
		return false
	}
	apart := (a.Hour()*60+a.Minute()-b.Hour()*60-b.Minute()+2160)%1440 - 720
	return time.Duration(apart)*time.Minute <= daily && time.Duration(-apart)*time.Minute <= daily
}
