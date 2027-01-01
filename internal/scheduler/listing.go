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

// toldVersion goes up when package episode reads something in another way.
const toldVersion = 1

// read makes a listing of a guide's programmes, which are by start.
func read(ps []library.Programme) listing {
	l := make(listing, len(ps))
	for i, p := range ps {
		r := episode.Read(episode.Programme{Title: p.Title, Subtitle: p.Subtitle, Description: p.Description, Episode: p.Episode})
		if r.Show == "" {
			r.Show = p.Title
		}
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
	out := make(listing, len(l))
	for i, e := range l {
		e.ID = e.ID.Only(episode.Judge(e.ID, shows[e.Show]))
		out[i] = e
	}
	return out
}

// remember is what to keep of the programmes around p for following it.
func remember(around []library.Programme, p *library.Programme) told {
	for i := range around {
		if around[i].Start.Equal(p.Start) && around[i].Title == p.Title {
			b, err := json.Marshal(read(around).judged())
			if err != nil {
				return told{} // a time out of range
			}
			return told{toldVersion, i, b}
		}
	}
	return told{}
}

// booked is the listing that the recording was booked from, and where its
// programme is in it. If there is none, it's the programme alone, without
// its texts: nobody knows whether they name the episode.
func (r *Recording) booked() (listing, int) {
	var l listing
	if r.Told.Version == toldVersion && json.Unmarshal(r.Told.Around, &l) == nil && r.Told.At < len(l) {
		return l, r.Told.At
	}
	e := r.Programme.entry()
	e.ID = e.ID.Only(episode.Telling{})
	return listing{e}, 0
}

// entry is the programme as it was booked.
func (p *Programme) entry() entry {
	return read([]library.Programme{{Title: p.Title, Subtitle: p.Subtitle, Description: p.Description, Episode: p.Episode, Start: p.Start, End: p.End}})[0]
}

// How well two programmes fit.
const (
	sameEpisode  = 8000
	sameTitle    = 4000 // nothing says that it's another episode
	unlikeTitle  = 2000 // but the texts differ
	sameDuration = 1000
)

// fit is how well e, of an older listing, fits n. 0: it's another programme.
func (e *entry) fit(n *entry) int {
	if e.Show != n.Show {
		return 0
	}
	score := 0
	switch titled := e.Title == n.Title; episode.Compare(e.ID, n.ID) {
	case episode.Same:
		if titled || e.Repeat == n.Repeat { // the guide may write the title in another way now
			score = sameEpisode
		}
	case episode.Unclear:
		if titled {
			score = sameTitle
		}
	case episode.Unlike:
		if titled {
			score = unlikeTitle
		}
	}
	if score == 0 {
		return 0
	}
	if (e.End.Sub(e.Start) - n.End.Sub(n.Start)).Abs() <= time.Minute {
		score += sameDuration
	}
	// Of equal ones, the one that has moved the least.
	return score - int(n.Start.Sub(e.Start).Abs()/time.Minute)
}

// find returns where programme at is in a later listing, or -1. Both are laid
// side by side without changing the order, so that as much as possible fits.
// It's ambiguous if two places are equally good.
func (l listing) find(at int, now listing, may func(entry) bool) (best int, ambiguous bool) {
	before, after := l[:at].fits(now), l[at+1:].reversed().fits(now.reversed())
	best = -1
	// Without the programme, as if it's gone.
	most := 0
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
		case total == most && best >= 0 && !now[j].Start.Equal(now[best].Start): // or it's there twice, with two titles
			ambiguous = true
		}
	}
	return best, ambiguous
}

// fits is how well the listing fits the first 0, 1, 2 and so on of now.
func (l listing) fits(now listing) []int {
	row := make([]int, len(now)+1)
	for i := range l {
		diagonal := 0
		for j := range now {
			above := row[j+1]
			row[j+1] = max(above, row[j])
			if f := l[i].fit(&now[j]); f > 0 {
				row[j+1] = max(row[j+1], diagonal+f)
			}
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
