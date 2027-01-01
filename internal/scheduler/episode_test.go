package scheduler

import (
	"cmp"
	"strings"
	"testing"

	"github.com/ralph/fibre-recorder/internal/auth"
	"github.com/ralph/fibre-recorder/internal/config"
)

// A block of episodes that moves by one place.
func TestFollowsTheEpisode(t *testing.T) {
	for name, test := range map[string]struct {
		before, after []string
		window        string
		title         string
	}{
		"by text": {
			[]string{"one 18:00 18:30 Sitcom|Alice moves in.", "one 18:30 19:00 Sitcom|Bob loses his keys.", "one 19:00 19:30 Sitcom|Carol learns to drive."},
			[]string{"one 18:30 19:00 Sitcom|Alice moves in.", "one 19:00 19:30 Sitcom|Bob loses his keys.", "one 19:30 20:00 Sitcom|Carol learns to drive."},
			"18:58:00-19:40:00", ""},
		"one text for all stays at its time": {
			[]string{"one 18:00 18:30 Sitcom|Funny.", "one 18:30 19:00 Sitcom|Funny.", "one 19:00 19:30 Sitcom|Funny."},
			[]string{"one 18:00 18:30 Sitcom|Alice moves in.", "one 18:30 19:00 Sitcom|Bob loses his keys.", "one 19:00 19:30 Sitcom|Funny."},
			"18:28:00-19:10:00", ""},
		"a corrected text stays at its time": {
			[]string{"one 18:00 18:30 Sitcom|Alice moves in.", "one 18:30 19:00 Sitcom|Bob loses his keys."},
			[]string{"one 18:00 18:30 Sitcom|Alice moves in.", "one 18:30 19:00 Sitcom|Bob loses his keys again."},
			"18:28:00-19:10:00", ""},
		"the title is written in another way": {
			[]string{"one 18:30 19:00 Cat &amp; Dog|Bob loses his keys."},
			[]string{"one 19:00 19:30 LIVE: Cat und Dog|Bob loses his keys."},
			"18:58:00-19:40:00", "Cat & Dog"},
		"a marked repeat isn't it": {
			[]string{"one 18:30 19:00 Sitcom|Bob loses his keys."},
			[]string{"one 20:30 21:00 Sitcom (Wh.)|Bob loses his keys."},
			"18:28:00-19:10:00", ""},
		"a corrected text doesn't send it to the repeat": {
			[]string{"one 18:30 19:00 Sitcom|Bob loses his keys.", "one 21:00 21:30 Sitcom|Bob loses his keys."},
			[]string{"one 18:30 19:00 Sitcom|Bob loses his keys again.", "one 21:00 21:30 Sitcom|Bob loses his keys."},
			"18:28:00-19:10:00", ""},
		"past the repeat": {
			[]string{"one 18:30 19:00 Sitcom|Bob loses his keys.", "one 21:00 21:30 Sitcom|Bob loses his keys."},
			[]string{"one 18:30 19:00 Sitcom|Alice moves in.", "one 19:00 19:30 Sitcom|Bob loses his keys.", "one 21:30 22:00 Sitcom|Bob loses his keys."},
			"18:58:00-19:40:00", ""},
		"a live programme that is gone isn't its rerun": {
			[]string{"one 18:30 19:00 LIVE: Match|The final.", "one 20:45 21:15 Match|The final."},
			[]string{"one 20:45 21:15 Match|The final."},
			"18:28:00-19:10:00", "LIVE: Match"},
		"gone isn't the repeat either": {
			[]string{"one 18:30 19:00 Sitcom|Bob loses his keys.", "one 21:00 21:30 Sitcom|Bob loses his keys."},
			[]string{"one 21:00 21:30 Sitcom|Bob loses his keys."},
			"18:28:00-19:10:00", ""},
		"nor with another text": {
			[]string{"one 18:30 19:00 Sitcom|Bob loses his keys.", "one 21:00 21:30 Sitcom|Bob loses his keys."},
			[]string{"one 21:00 21:30 Sitcom"},
			"18:28:00-19:10:00", ""},
		"nor the other part with the same number": {
			[]string{"one 18:30 19:00 Sitcom (1/2)#S01E05"},
			[]string{"one 18:30 19:00 Sitcom (2/2)#S01E05", "one 19:30 20:00 Sitcom (1/2)#S01E05"},
			"19:28:00-20:10:00", "Sitcom (1/2)"},
		"nor the other part in the guide's own field": {
			[]string{"one 18:30 19:00 Sitcom#S01E05 Part 1"},
			[]string{"one 18:30 19:00 Sitcom#S01E05 Part 2", "one 19:30 20:00 Sitcom#S01E05 Part 1"},
			"19:28:00-20:10:00", ""},
		"two numbers, and one is left": {
			[]string{"one 18:00 18:30 Sitcom (S01E04)#E04", "one 18:30 19:00 Sitcom (S01E05)#E05"},
			[]string{"one 18:00 18:30 News", "one 18:30 19:00 Sitcom#E04", "one 19:00 19:30 Sitcom#E05"},
			"18:58:00-19:40:00", "Sitcom (S01E05)"},
		"a worded number counts": {
			[]string{"one 18:30 19:00 Sitcom#Folge 3"},
			[]string{"one 18:30 19:00 Sitcom", "one 19:30 20:00 Sitcom#Folge 3"},
			"19:28:00-20:10:00", ""},
		"twice in the guide, only with texts": {
			[]string{"one 18:00 18:30 Sitcom|Alice moves in.", "one 18:30 19:00 Sitcom|Bob loses his keys.", "one 18:30 19:00 NEU: Sitcom|Bob loses his keys."},
			[]string{"one 18:30 19:00 Sitcom|Alice moves in.", "one 19:00 19:30 Sitcom|Bob loses his keys.", "one 19:00 19:30 NEU: Sitcom|Bob loses his keys."},
			"18:58:00-19:40:00", ""},
		"twice in the guide with two titles": {
			[]string{"one 18:30 19:00 Sitcom#S01E05", "one 18:30 19:00 NEU: Sitcom#S01E05"},
			[]string{"one 19:00 19:30 Sitcom#S01E05", "one 19:00 19:30 NEU: Sitcom#S01E05"},
			"18:58:00-19:40:00", ""},
		"a year isn't an episode": {
			[]string{"one 18:00 18:30 Sitcom (2018)|Alice moves in.", "one 18:30 19:00 Sitcom (2018)|Bob loses his keys."},
			[]string{"one 18:30 19:00 Sitcom (2018)|Alice moves in.", "one 19:00 19:30 Sitcom (2018)|Bob loses his keys."},
			"18:58:00-19:40:00", "Sitcom (2018)"},
		"nor an episode with another number": {
			[]string{"one 18:30 19:00 Sitcom"},
			[]string{"one 18:30 19:00 Sitcom (5)", "one 19:30 20:00 Sitcom"},
			"19:28:00-20:10:00", ""},
	} {
		t.Run(name, func(t *testing.T) {
			onBench(t, func(b *bench) {
				b.guide(test.before...)
				r := b.book("One 18:30 " + cmp.Or(test.title, "Sitcom"))
				b.guide(test.after...)
				b.goTo("00:02")
				b.window(r, test.window)
				b.stop() // and after a restart
				b.start()
				b.window(r, test.window)
			})
		})
	}
}

// Neighbours that are both booked stay two different episodes.
func TestFollowsNeighbours(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 18:00 18:30 Sitcom|Alice moves in.", "one 18:30 19:00 Sitcom|Bob loses his keys.")
		alice, bob := b.book("One 18:00 Sitcom"), b.book("One 18:30 Sitcom")
		b.guide("one 18:30 19:00 Sitcom|Alice moves in.", "one 19:00 19:30 Sitcom|Bob loses his keys.")
		b.goTo("00:02")
		for r, want := range map[*Recording]string{alice: "18:30", bob: "19:00"} {
			if got, _ := b.get(r); !got.Start.Equal(b.at(want)) {
				t.Errorf("starts at %v, want %s", got.Start, want)
			}
		}
	})
}

// Without texts, the order tells them apart.
func TestFollowsTheOrder(t *testing.T) {
	before := []string{"one 17:00 18:00 News", "one 18:00 18:30 Sitcom", "one 18:30 19:00 Sitcom", "one 19:00 19:30 Sitcom", "one 19:30 21:00 Film"}
	for name, test := range map[string]struct {
		after               []string
		first, second, last string // where the three are then
	}{
		"something new before them": {
			[]string{"one 17:00 18:00 News", "one 18:00 18:30 Special", "one 18:30 19:00 Sitcom", "one 19:00 19:30 Sitcom", "one 19:30 20:00 Sitcom", "one 20:00 21:30 Film"},
			"18:30", "19:00", "19:30"},
		"a longer programme before them": {
			[]string{"one 17:00 18:20 News", "one 18:20 18:50 Sitcom", "one 18:50 19:20 Sitcom", "one 19:20 19:50 Sitcom", "one 19:50 21:20 Film"},
			"18:20", "18:50", "19:20"},
		"something new between them": {
			[]string{"one 17:00 18:00 News", "one 18:00 18:30 Sitcom", "one 18:30 19:00 Special", "one 19:00 19:30 Sitcom", "one 19:30 20:00 Sitcom", "one 20:00 21:30 Film"},
			"18:00", "19:00", "19:30"},
		"real texts come in": {
			[]string{"one 17:00 18:00 News|Today.", "one 18:00 18:30 Sitcom|Alice moves in.", "one 18:30 19:00 Sitcom|Bob loses his keys.", "one 19:00 19:30 Sitcom|Carol learns to drive.", "one 19:30 21:00 Film|Love."},
			"18:00", "18:30", "19:00"},
		"all gone": {
			[]string{"one 17:00 18:00 News", "one 18:00 21:00 Special"},
			"18:00", "18:30", "19:00"},
		"an empty guide": {nil, "18:00", "18:30", "19:00"},
	} {
		t.Run(name, func(t *testing.T) {
			onBench(t, func(b *bench) {
				b.set(func(c *config.Recording) { c.MaxConcurrent = 3 })
				b.guide(before...)
				booked := []*Recording{b.book("One 18:00 Sitcom"), b.book("One 18:30 Sitcom"), b.book("One 19:00 Sitcom")}
				check := func(want ...string) {
					t.Helper()
					for i, r := range booked {
						if got, _ := b.get(r); !got.Start.Equal(b.at(want[i])) {
							t.Errorf("%d starts at %s, want %s", i, got.Start.Format("15:04"), want[i])
						}
					}
				}
				b.guide(test.after...)
				b.goTo("00:02")
				check(test.first, test.second, test.last)
				// A guide that was wrong leaves nothing behind.
				b.guide(before...)
				b.goTo("00:04")
				check("18:00", "18:30", "19:00")
			})
		})
	}
}

// An episode that is gone isn't its neighbour.
func TestGoneIsGone(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 18:00 18:30 Sitcom", "one 18:30 19:00 Sitcom", "one 19:00 19:30 Sitcom", "one 19:30 21:00 Film")
		r := b.book("One 18:30 Sitcom")
		b.guide("one 18:00 18:30 Sitcom", "one 18:30 19:00 Special", "one 19:00 19:30 Sitcom", "one 19:30 21:00 Film")
		b.goTo("00:02")
		b.window(r, "18:28:00-19:10:00")
		b.expect(r, "scheduled", "scheduled")
	})
}

// A guide that has a programme twice has it recorded once.
func TestJoinsTheOtherTitle(t *testing.T) {
	for name, test := range map[string]struct {
		first, second string
		joins         bool
	}{
		"marked as new":  {"Sitcom|Bob loses his keys.", "NEU: Sitcom|Bob loses his keys.", true},
		"without a text": {"Sitcom", "NEU: Sitcom", true},
		"another number": {"Sitcom (1)", "Sitcom (2)", false},
		"another show":   {"Sitcom", "Soap", false},
	} {
		t.Run(name, func(t *testing.T) {
			onBench(t, func(b *bench) {
				b.guide("one 18:30 19:00 "+test.first, "one 18:30 19:00 "+test.second)
				title, _, _ := strings.Cut(test.first, "|")
				r := b.book("One 18:30 " + title)
				title, _, _ = strings.Cut(test.second, "|")
				o, created := b.books(auth.Admin, Request{ChannelID: b.channels["One"], Programme: &ProgrammeRef{b.at("18:30"), title}})
				if created == test.joins || (o.ID == r.ID) != test.joins {
					t.Errorf("created %v", created)
				}
			})
		})
	}
}

// A booking from before episodes were recognised is followed by title and time,
// and its number.
func TestFollowsAnOldBooking(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 18:30 19:00 Sitcom|Bob loses his keys.", "two 18:30 19:00 Soap#S01E05")
		sitcom, soap := b.book("One 18:30 Sitcom"), b.book("Two 18:30 Soap")
		b.stop()
		if _, err := b.st.DB().ExecContext(b.Context(), `UPDATE recordings SET programme = json_remove(programme, '$.told')`); err != nil {
			b.Fatal(err)
		}
		b.start()
		b.guide("one 18:30 19:00 Sitcom|Alice moves in.", "one 19:00 19:30 Sitcom|Bob loses his keys.",
			"two 18:30 19:00 Soap#S01E04", "two 19:00 19:30 Soap#S01E05")
		b.goTo("00:02")
		b.window(sitcom, "18:28:00-19:10:00")
		b.window(soap, "18:58:00-19:40:00")
	})
}

// What was recognised is for the recorder alone.
func TestToldStaysInside(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 18:30 19:00 Sitcom|Bob loses his keys.")
		r, _ := b.get(b.book("One 18:30 Sitcom"))
		if l, i := r.booked(); l[i].ID.Text == "" {
			t.Error("the text should tell")
		}
		if s := document(r.Programme).(string); strings.Contains(s, "told") {
			t.Error(s)
		}
	})
}

// Whoever books the same programme under its new title joins.
func TestJoinsUnderANewTitle(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 18:30 19:00 Match|The final.")
		r := b.book("One 18:30 Match")
		b.guide("one 18:45 19:15 LIVE: Match|The final.")
		o, created := b.books(auth.Admin, Request{ChannelID: b.channels["One"], Programme: &ProgrammeRef{b.at("18:45"), "LIVE: Match"}})
		if created || o.ID != r.ID {
			t.Errorf("booked again: %v", created)
		}
	})
}
