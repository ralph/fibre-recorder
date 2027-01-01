package scheduler

import (
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/library"
)

// A guide that hasn't changed moves nothing, whatever is in it, and one that
// is late as a whole moves everything with it.
func TestFindsItself(t *testing.T) {
	t.Parallel()
	pick := func(r *rand.Rand, from string) string {
		return strings.Split(from, ",")[r.IntN(strings.Count(from, ",")+1)]
	}
	for seed := range uint64(2000) {
		r := rand.New(rand.NewPCG(seed, 0))
		var ps, late []library.Programme
		for at := day; at.Before(day.Add(2 * moveMax)); {
			end := at.Add(time.Duration(1+r.IntN(4)) * 15 * time.Minute)
			p := library.Programme{Start: at, End: end, Title: pick(r, "News,Sitcom,Sitcom,Sitcom (Wh.),Sitcom (5),Film"), Subtitle: pick(r, ",,The Risk,Folge 3"), Description: pick(r, ",Funny.,Alice moves in.")}
			ps = append(ps, p)
			p.Start, p.End = p.Start.Add(5*time.Minute), p.End.Add(5*time.Minute)
			late = append(late, p)
			at = end
		}
		at := r.IntN(len(ps))
		before, i := (&Recording{Told: remember(ps, &ps[at])}).booked()
		for _, now := range [][]library.Programme{ps, late} {
			if got, ambiguous := before.find(i, read(now), func(entry) bool { return true }); got != at || ambiguous {
				t.Fatalf("seed %d: %d is at %d, ambiguous %v", seed, at, got, ambiguous)
			}
		}
	}
}

// BenchmarkFind looks for a programme among those of six hours, as for every
// recording booked when a guide has changed.
func BenchmarkFind(b *testing.B) {
	var ps []library.Programme
	for i := range 24 {
		start := day.Add(time.Duration(i) * 15 * time.Minute)
		ps = append(ps, library.Programme{Title: "Sitcom", Start: start, End: start.Add(15 * time.Minute), Description: strings.Repeat("A longer text about it. ", 20) + start.String()})
	}
	r := &Recording{Told: remember(ps, &ps[9])}
	b.ReportAllocs()
	for b.Loop() {
		before, at := r.booked()
		before.find(at, read(ps), func(entry) bool { return true })
	}
}
