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
		r := episode.Read(episode.Programme{Title: p.Title, Subtitle: p.Subtitle, Description: p.Description, Episode: p.Episode})
		l[i] = entry{Show: short(r.Show), Title: short(p.Title), Repeat: r.Repeat, ID: r.ID, Start: p.Start, End: p.End}
	}
	return l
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
// can have with several titles: the one with this title, if there is one.
// places are where the entries were.
func (l listing) once(title string) (out listing, places []int) {
next:
	for i, e := range l {
		for j := len(out) - 1; j >= 0 && out[j].Start.Equal(e.Start); j-- {
			if out[j].Show == e.Show && out[j].Repeat == e.Repeat && episode.Compare(out[j].ID, e.ID) != episode.Other {
				if e.Title == title {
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
	l, places := read(around).judged().once(short(p.Title))
	for i, place := range places {
		if around[place].Start.Equal(p.Start) && around[place].Title == p.Title {
			b, err := json.Marshal(l)
			if err != nil {
				return told{} // a time out of range
			}
			return told{episode.Version, i, b}
		}
	}
	return told{}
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
	if (e.End.Sub(e.Start) - n.End.Sub(n.Start)).Abs() <= time.Minute {
		score += sameDuration
	}
	// Of equal ones, the one that has moved the least.
	return score - int(n.Start.Sub(e.Start).Abs()/time.Second)
}

// find returns where programme at is in a later listing, or -1. It's ambiguous
// if two places are equally good.
func (l listing) find(at int, now listing, may func(entry) bool) (best int, ambiguous bool) {
	now, places := now.once(l[at].Title)
	if only := l.only(at, now, may, sameEpisode); only >= 0 {
		return places[only], false
	}
	best, most, ambiguous := l.align(at, now, may)
	if best < 0 {
		best = l.only(at, now, may, sameTitle)
	} else if k := slices.IndexFunc(now, func(e entry) bool { return e.Start.Equal(l[at].Start) && e.Title == l[at].Title }); k >= 0 && k != best && may(now[k]) &&
		l[at].how(&now[best]) <= l[at].how(&now[k])+sameTitle-unlikeTitle && l[at].how(&now[k]) > 0 {
		// Something is where it was. If nothing else needs that place, it's
		// still the programme, and the better one is new.
		if _, without, _ := l.align(at, slices.Delete(slices.Clone(now), k, k+1), may); without == most {
			best, ambiguous = k, false
		}
	}
	if best >= 0 {
		best = places[best]
	}
	return best, ambiguous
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

// only returns the one entry that fits programme at this well, if it fits
// nothing else from before like that. Then it's found in any order. Or -1.
func (l listing) only(at int, now listing, may func(entry) bool, how int) int {
	found := -1
	for j := range now {
		if l[at].how(&now[j]) < how {
			continue
		}
		if found >= 0 || !may(now[j]) || slices.IndexFunc(l, func(e entry) bool { return e.how(&now[j]) >= how }) != at ||
			slices.ContainsFunc(l[at+1:], func(e entry) bool { return e.how(&now[j]) >= how }) {
			return -1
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
