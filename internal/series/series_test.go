package series

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/episode"
)

var zone = func() *time.Location {
	z, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		panic(err)
	}
	return z
}()

// showings reads "2 20:15 90 Title|Text": the day of March 2027 (the 1st is a
// Monday, the clocks change on the 28th), the start and the minutes.
func showings(t *testing.T, r *Rule, lines ...string) (out []Showing) {
	t.Helper()
	for _, l := range lines {
		var day, h, m, long int
		if _, err := fmt.Sscanf(l, "%d %d:%d %d", &day, &h, &m, &long); err != nil {
			t.Fatal(l, err)
		}
		title, text, _ := strings.Cut(strings.SplitN(l, " ", 4)[3], "|")
		start := time.Date(2027, 3, day, h, m, 0, 0, zone)
		e := episode.Read(episode.Programme{Title: title, Description: text})
		if _, member, ok := episode.Family(title); r.Family && ok && e.ID.Name == "" {
			e.ID.Name = member
		}
		if r.Shows(title) {
			out = append(out, Showing{title, start, start.Add(time.Duration(long) * time.Minute), e.Repeat, e.ID})
		}
	}
	return out
}

func clock(h, m int) *Clock { c := Clock(h*60 + m); return &c }

func TestDecide(t *testing.T) {
	for name, test := range map[string]struct {
		rule Rule
		in   []string
		want string
	}{
		"a soap and its repeat the next morning": {Rule{Show: "soap"},
			[]string{"1 19:40 30 Soap|Ann leaves.", "2 09:00 30 Soap|Ann leaves.", "2 19:40 30 Soap|Ben stays.", "3 09:00 30 Soap|Ben stays."},
			"record repeat record repeat"},
		"with repeats": {Rule{Show: "soap", Repeats: true},
			[]string{"1 19:40 30 Soap|Ann leaves.", "2 09:00 30 Soap|Ann leaves."},
			"record record"},
		"by number": {Rule{Show: "soap"},
			[]string{"1 19:40 30 Soap (3741)", "2 09:00 30 Soap (3741)", "2 19:40 30 Soap (3742)"},
			"record repeat record"},
		"an equal number with another text": {Rule{Show: "soap"},
			[]string{"1 19:40 30 Soap (12)|Ann leaves.", "3 19:40 30 Soap (12)|Ben stays."},
			"record record"},
		"a block with one text": {Rule{Show: "cartoon"},
			[]string{"1 07:00 15 Cartoon|Fun for all.", "1 07:15 15 Cartoon|Fun for all.", "1 07:30 15 Cartoon|Fun for all."},
			"record record record"},
		"an evening show with one text": {Rule{Show: "dance night", Evening: clock(20, 15)},
			[]string{"5 20:15 180 Dance Night|Stars dance.", "6 01:30 180 Dance Night|Stars dance.", "13 20:15 180 Dance Night|Stars dance.", "20 20:15 180 Dance Night|Stars dance."},
			"record probably_repeat record record"},
		"and without any": {Rule{Show: "dance night", Evening: clock(20, 15)},
			[]string{"5 20:15 180 Dance Night", "6 01:30 180 Dance Night", "13 21:30 180 Dance Night"},
			"record probably_repeat record"},
		"one at night that can be recognised": {Rule{Show: "dance night", Evening: clock(20, 15)},
			[]string{"5 20:15 180 Dance Night|The first.", "6 01:30 180 Dance Night|The second."},
			"record record"},
		"an evening show that is wanted in the morning": {Rule{Show: "dance night", At: clock(10, 0), Evening: clock(20, 15)},
			[]string{"5 20:15 180 Dance Night", "6 10:00 180 Dance Night"},
			"other_time record"},
		"Saturdays around 18:30": {Rule{Show: "match day", At: clock(18, 30), Days: []time.Weekday{time.Saturday}},
			[]string{"5 18:30 60 Match Day", "6 15:30 240 Match Day", "6 18:00 60 Match Day", "6 19:01 60 Match Day", "7 18:30 60 Match Day"},
			"other_time other_time record other_time other_time"},
		"after midnight it's the day before": {Rule{Show: "late", At: clock(23, 50), Days: []time.Weekday{time.Friday}},
			[]string{"6 00:10 60 Late", "6 23:50 60 Late"},
			"record other_time"},
		"the clocks change": {Rule{Show: "late", At: clock(18, 30)},
			[]string{"27 18:30 60 Late|One.", "28 18:30 60 Late|Two.", "29 19:30 60 Late|Three."},
			"record record other_time"},
		"a family": {Rule{Show: "detectives", Family: true},
			[]string{"1 20:15 90 Detectives: The Key", "2 01:00 90 Detectives: The Key", "3 20:15 90 Detectives: The Lock", "4 20:15 90 Detectives on Holiday", "5 20:15 90 Detectives"},
			"record repeat record record"},
		"one of a family": {Rule{Show: "detectives the key"},
			[]string{"1 20:15 90 Detectives: The Key", "3 20:15 90 Detectives: The Lock"},
			"record"},
		"live and not": {Rule{Show: "match day"},
			[]string{"1 18:30 60 LIVE: Match Day|The final.", "2 09:00 60 Match Day (Wh.)|The final."},
			"record repeat"},
	} {
		t.Run(name, func(t *testing.T) {
			test.rule.Zone = zone
			in := showings(t, &test.rule, test.in...)
			got := reasons(test.rule.Decide(in, in, nil, func(Showing) bool { return true }))
			if got != test.want {
				t.Errorf("got  %s\nwant %s", got, test.want)
			}
		})
	}
}

func reasons(ds []Decision) string {
	s := make([]string, len(ds))
	for i, d := range ds {
		s[i] = string(d.Reason)
	}
	return strings.Join(s, " ")
}

func TestPast(t *testing.T) {
	r := &Rule{Show: "soap", Zone: zone}
	in := showings(t, r, "1 19:40 30 Soap (3741)", "2 09:00 30 Soap (3741)", "3 14:00 30 Soap (3741)")
	for state, want := range map[State]string{
		Planned: "record repeat repeat",
		Had:     "record repeat repeat",
		Missing: "record repeat repeat",
		Skipped: "skipped repeat repeat",
	} {
		if got := reasons(r.Decide(in, in, []Past{{Showing: in[0], State: state}}, func(Showing) bool { return true })); got != want {
			t.Errorf("%s: %s, want %s", state, got, want)
		}
	}
	// The rule has changed: what is booked is decided on again.
	late := Clock(9 * 60)
	now := &Rule{Show: "soap", Zone: zone, At: &late}
	open := []Past{{Showing: in[0], State: Planned, Ref: "a", Open: true}, {Showing: in[1], State: Planned, Ref: "b", Open: true}}
	got := now.Decide(in, in, open, func(Showing) bool { t.Error("it has room already"); return false })
	if reasons(got) != "other_time record other_time" || got[0].Ref != "a" || got[1].Ref != "b" || got[2].Ref != "" {
		t.Errorf("%+v", got)
	}
	// Somebody is in the way of the first: the next one is taken.
	full := func(s Showing) bool { return !s.Start.Equal(in[0].Start) }
	if got := reasons(r.Decide(in, in, nil, full)); got != "in_the_way record repeat" {
		t.Error(got)
	}
	// What is booked already stays, also if the guide puts one before it.
	if got := reasons(r.Decide(in, in, []Past{{Showing: in[1], State: Planned}}, full)); got != "repeat record repeat" {
		t.Error(got)
	}
}

func TestForgets(t *testing.T) {
	r := &Rule{Show: "trilogy", Zone: zone}
	for title, want := range map[string]string{"Trilogy (1/3)": "record", "Trilogy (S01E01)": "repeat", "Trilogy (17)": "record"} {
		in := showings(t, r, "1 20:15 90 "+title)
		old := in[0]
		old.Start = old.Start.AddDate(-1, 0, 0)
		if got := reasons(r.Decide(in, in, []Past{{Showing: old, State: Had}}, func(Showing) bool { return true })); got != want {
			t.Errorf("%s: %s, want %s", title, got, want)
		}
	}
}

// The same guide gives the same again, when what was decided is booked.
func TestStable(t *testing.T) {
	r := &Rule{Show: "soap", Zone: zone}
	in := showings(t, r, "1 19:40 30 Soap|A.", "2 09:00 30 Soap|A.", "2 19:40 30 Soap|B.", "3 09:00 30 Soap|B.", "3 19:40 30 Soap")
	yes := func(Showing) bool { return true }
	first := r.Decide(in, in, nil, yes)
	var past []Past
	for _, d := range first {
		if d.Reason == Record {
			past = append(past, Past{Showing: d.Showing, State: Planned})
		}
	}
	slices.Reverse(past)
	if again := r.Decide(in, in, past, func(Showing) bool { t.Error("books again"); return true }); reasons(again) != reasons(first) {
		t.Errorf("%s, then %s", reasons(first), reasons(again))
	}
}

// When the clocks go back, 02:15 is there twice.
func TestClocksGoBack(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	r := &Rule{At: clock(2, 15), Days: []time.Weekday{time.Sunday}, Zone: berlin}
	for utc, want := range map[string]bool{
		"2027-10-31T00:15:00Z": true, "2027-10-31T01:15:00Z": true, // the 31st is a Sunday
		"2027-10-31T02:15:00Z": false, "2027-10-30T00:15:00Z": false,
	} {
		at, err := time.Parse(time.RFC3339, utc)
		if err != nil {
			t.Fatal(err)
		}
		if got := r.InTime(at); got != want {
			t.Errorf("%s: %v", utc, got)
		}
	}
}
