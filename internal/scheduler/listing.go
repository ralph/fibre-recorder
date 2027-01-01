package scheduler

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"time"

	"github.com/ralph/fibre-recorder/internal/episode"
	"github.com/ralph/fibre-recorder/internal/library"
)

// listing is what a channel has for some hours, in order. Compared with a
// later one, it tells where a programme is now, even if all episodes of a
// block look the same: the third one after the news is still that
// (decision 57).
type listing []entry

// entry is a programme in a listing. It's stored with a recording, so it's
// short: titles are hashes.
type entry struct {
	Show   string     `json:"s"`
	Title  string     `json:"t"`
	Repeat bool       `json:"r,omitempty"`
	ID     episode.ID `json:"i,omitzero"`
	Start  time.Time  `json:"a"`
	End    time.Time  `json:"b"`
}

// told is a booked programme among those around it. Version is the rules it
// was read with: with others, hashes and numbers can't be compared.
type told struct {
	Version int             `json:"v"`
	At      int             `json:"at"`
	Around  json.RawMessage `json:"around"` // a listing; only following needs it
}

// read makes a listing of a guide's programmes, which are by start.
func read(ps []library.Programme) listing {
	l := make(listing, len(ps))
	for i, p := range ps {
		r := readProgramme(p)
		l[i] = entry{Show: short(r.Show), Title: short(p.Title), Repeat: r.Repeat, ID: r.ID, Start: p.Start, End: p.End}
	}
	return l
}

func readProgramme(p library.Programme) episode.Reading {
	return episode.Read(episode.Programme{Title: p.Title, Subtitle: p.Subtitle, Description: p.Description, Episode: p.Episode})
}

func short(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:6])
}

// judged leaves only the texts that name an episode.
func (l listing) judged() listing {
	shows := map[string][]episode.Showing{}
	for _, e := range l {
		shows[e.Show] = append(shows[e.Show], episode.Showing{ID: e.ID, Start: e.Start, End: e.End})
	}
	for i, e := range l {
		l[i].ID = episode.Judge(e.ID, shows[e.Show])
	}
	return l
}

// once leaves one of the entries that are the same programme, which a guide
// can have with several titles: the one that is the most like p. places are
// where the entries were.
func (l listing) once(p entry) (out listing, places []int) {
	like := func(e entry) int {
		if e.Title == p.Title {
			return p.how(&e) + 1
		}
		return p.how(&e)
	}
next:
	for i, e := range l {
		for j := len(out) - 1; j >= 0 && out[j].Start.Equal(e.Start); j-- {
			if out[j].Show == e.Show && out[j].Repeat == e.Repeat && episode.Compare(out[j].ID, e.ID) != episode.Other {
				if like(e) > like(out[j]) {
					out[j], places[j] = e, i
				}
				continue next
			}
		}
		out, places = append(out, e), append(places, i)
	}
	return out, places
}

// remember is what to keep of the programmes around p for following it.
func remember(around []library.Programme, p *library.Programme) told {
	at := slices.IndexFunc(around, func(o library.Programme) bool { return o.Start.Equal(p.Start) && o.Title == p.Title })
	if at < 0 {
		return told{}
	}
	l := read(around).judged()
	l, places := l.once(l[at])
	b, err := json.Marshal(l)
	if err != nil {
		return told{} // a time out of range
	}
	return told{episode.Version, slices.Index(places, at), b}
}

// booked is the listing that the recording was booked from, and where its
// programme is in it. If there is none, it's the programme alone, where the
// guide last had it: without its length, so that only the distance counts, and
// without its texts, as nobody knows whether they name the episode.
func (r *Recording) booked() (listing, int) {
	var l listing
	if r.Told.Version == episode.Version && json.Unmarshal(r.Told.Around, &l) == nil && r.Told.At < len(l) {
		return l, r.Told.At
	}
	e := r.Programme.entry()
	e.ID.Name, e.ID.Text = "", ""
	e.Start, e.End = r.GuideStart, r.GuideStart
	return listing{e}, 0
}

// entry is the programme as it was booked.
func (p *Programme) entry() entry {
	return read([]library.Programme{{Title: p.Title, Subtitle: p.Subtitle, Description: p.Description, Episode: p.Episode, Start: p.Start, End: p.End}})[0]
}

// How well two programmes fit, less a point for every second that one has
// moved. The order has to count more than how far that is, and that more than a
// text or a length that may just have been corrected.
const (
	sameEpisode  = 480_000
	sameTitle    = 240_000 // nothing says that it's another episode
	unlikeTitle  = 234_000 // but the texts differ
	sameDuration = 12_000
)

// how says what makes e, of an older listing, and n the same programme. 0:
// they aren't.
func (e *entry) how(n *entry) int {
	if e.Show != n.Show {
		return 0
	}
	titled := e.Title == n.Title
	switch verdict := episode.Compare(e.ID, n.ID); {
	case verdict == episode.Same && (titled || e.Repeat == n.Repeat): // the guide may write the title in another way now
		return sameEpisode
	case verdict == episode.Other || !titled:
		return 0
	case verdict == episode.Unlike:
		return unlikeTitle
	}
	return sameTitle
}

// fit is how well e, of an older listing, fits n. 0: it's another programme.
func (e *entry) fit(n *entry) int {
	score := e.how(n)
	if score == 0 {
		return 0
	}
	if e.End.After(e.Start) && (e.End.Sub(e.Start)-n.End.Sub(n.Start)).Abs() <= time.Minute {
		score += sameDuration
	}
	// Of equal ones, the one that has moved the least.
	return score - int(n.Start.Sub(e.Start).Abs()/time.Second)
}

// find returns where programme at is in a later listing, or -1. It's ambiguous
// if two places are equally good.
func (l listing) find(at int, now listing, may func(entry) bool) (best int, ambiguous bool) {
	now, places := now.once(l[at])
	// What can be recognised is found in any order.
	pairs := l.pairs(now)
	if j := pairs[at]; j >= 0 && may(now[j]) {
		return places[j], false
	}
	best, most, ambiguous := l.align(at, now, may)
	if best < 0 || slices.Contains(pairs, best) {
		// Its place is another one's, or there is none: it's among the rest.
		rest, left := l.without(func(i int) bool { return i != at && pairs[i] >= 0 }), now.without(func(j int) bool { return slices.Contains(pairs, j) })
		i, _, unsure := rest.entries.align(slices.Index(rest.places, at), left.entries, may)
		if i < 0 {
			i, unsure = rest.entries.only(slices.Index(rest.places, at), left.entries, may), false
		}
		if i < 0 {
			return -1, false
		}
		return places[left.places[i]], unsure
	}
	k := slices.IndexFunc(now, func(e entry) bool { return e.Start.Equal(l[at].Start) && e.Title == l[at].Title })
	if k >= 0 && k != best && !slices.Contains(pairs, k) && may(now[k]) && l[at].how(&now[k]) > 0 && l[at].how(&now[best]) <= l[at].how(&now[k])+sameTitle-unlikeTitle {
		// Something is where it was. If nothing else needs that place, it's
		// still the programme, and the better one is new.
		if _, without, _ := l.align(at, slices.Delete(slices.Clone(now), k, k+1), may); without == most {
			best, ambiguous = k, false
		}
	}
	return places[best], ambiguous
}

// part is some entries of a listing, and where they are in it.
type part struct {
	entries listing
	places  []int
}

func (l listing) without(drop func(int) bool) (p part) {
	for i, e := range l {
		if !drop(i) {
			p.entries, p.places = append(p.entries, e), append(p.places, i)
		}
	}
	return p
}

// pairs returns for each entry the one of now that is the same episode, if
// there is exactly one in both. -1: there isn't.
func (l listing) pairs(now listing) []int {
	pairs, wanted := make([]int, len(l)), make([]int, len(now))
	for i := range l {
		pairs[i] = -1
		n := 0
		for j := range now {
			if l[i].how(&now[j]) == sameEpisode {
				pairs[i] = j
				wanted[j]++
				n++
			}
		}
		if n > 1 {
			pairs[i] = -1
		}
	}
	for i, j := range pairs {
		if j >= 0 && wanted[j] > 1 {
			pairs[i] = -1
		}
	}
	return pairs
}

// align lays both listings side by side without changing the order, so that as
// much as possible fits, and returns where programme at ends up and how well it
// all fits. -1: better without it.
func (l listing) align(at int, now listing, may func(entry) bool) (best, most int, ambiguous bool) {
	before, after := l[:at].fits(now), l[at+1:].reversed().fits(now.reversed())
	best = -1
	for j := range len(now) + 1 {
		most = max(most, before[j]+after[len(now)-j])
	}
	for j := range now {
		f := l[at].fit(&now[j])
		if f == 0 || !may(now[j]) {
			continue
		}
		switch total := before[j] + f + after[len(now)-j-1]; {
		case total > most:
			best, most, ambiguous = j, total, false
		case total == most && best >= 0:
			ambiguous = true
		}
	}
	return best, most, ambiguous
}

// only returns the one entry that can be programme at, if it can't be another
// one from before. Then they have changed places. Or -1.
func (l listing) only(at int, now listing, may func(entry) bool) int {
	found := -1
	for j := range now {
		if l[at].how(&now[j]) < sameTitle {
			continue
		}
		if found >= 0 || !may(now[j]) {
			return -1
		}
		for i := range l {
			if i != at && l[i].how(&now[j]) >= sameTitle {
				return -1
			}
		}
		found = j
	}
	return found
}

// fits is how well the listing fits the first 0, 1, 2 and so on of now.
func (l listing) fits(now listing) []int {
	row := make([]int, len(now)+1)
	for i := range l {
		diagonal := 0
		for j := range now {
			above := row[j+1]
			row[j+1] = max(above, row[j], diagonal+l[i].fit(&now[j]))
			diagonal = above
		}
	}
	return row
}

func (l listing) reversed() listing {
	l = slices.Clone(l)
	slices.Reverse(l)
	return l
}
