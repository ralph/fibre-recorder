package scheduler

import (
	"cmp"
	"strings"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/auth"
	"github.com/ralph/fibre-recorder/internal/config"
	"github.com/ralph/fibre-recorder/internal/library"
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
		"the same number in another season": {
			[]string{"one 18:30 19:00 Sitcom#Staffel 1, Folge 5"},
			[]string{"one 18:30 19:00 Special", "one 19:30 20:00 Sitcom#Staffel 2, Folge 5"},
			"18:28:00-19:10:00", ""},
		"it has changed places": {
			[]string{"one 18:30 19:00 Sitcom", "one 19:00 21:00 Film"},
			[]string{"one 18:30 20:30 Film", "one 20:30 21:00 Sitcom"},
			"20:28:00-21:10:00", ""},
		"two episodes have swapped": {
			[]string{"one 18:00 18:30 Sitcom|Alice moves in.", "one 18:30 19:00 Sitcom|Bob loses his keys."},
			[]string{"one 18:00 18:30 Sitcom|Bob loses his keys.", "one 18:30 19:00 Sitcom|Alice moves in."},
			"17:58:00-18:40:00", ""},
		"now the last of the block": {
			[]string{"one 18:30 19:00 Sitcom|Alice moves in.", "one 19:00 19:30 Sitcom|Bob loses his keys.", "one 19:30 20:00 Sitcom|Carol learns to drive."},
			[]string{"one 18:30 19:00 Sitcom|Bob loses his keys.", "one 19:00 19:30 Sitcom|Carol learns to drive.", "one 19:30 20:00 Sitcom|Alice moves in."},
			"19:28:00-20:10:00", ""},
		"a field comes in": {
			[]string{"one 18:30 19:00 Sitcom (3741)"},
			[]string{"one 18:40 19:10 Sitcom (3741)#E12"},
			"18:38:00-19:20:00", "Sitcom (3741)"},
		"two new titles, and one has the number": {
			[]string{"one 18:30 19:00 Sitcom#S01E05"},
			[]string{"one 19:00 19:30 LIVE: Sitcom", "one 19:00 19:30 NEW: Sitcom#S01E05"},
			"18:58:00-19:40:00", ""},
		"marked and unmarked": {
			[]string{"one 18:30 19:00 Sitcom#S01E05"},
			[]string{"one 19:00 19:30 NEU: Sitcom (Wh.)#S01E05", "one 19:00 19:30 NEW: Sitcom#S01E05"},
			"18:58:00-19:40:00", ""},
		"longer, and a new one later": {
			[]string{"one 18:30 19:00 Sitcom", "one 19:00 21:00 Film"},
			[]string{"one 18:30 19:10 Sitcom", "one 19:10 21:10 Film", "one 21:10 21:40 Sitcom"},
			"18:28:00-19:20:00", ""},
		"another text, and a new one without": {
			[]string{"one 18:30 19:00 Sitcom|Bob loses his keys.", "one 19:00 20:00 Film"},
			[]string{"one 18:30 19:00 Sitcom|Bob finds his keys.", "one 19:00 20:00 Film", "one 20:00 20:30 Sitcom"},
			"18:28:00-19:10:00", ""},
		"two titles, and one is left": {
			[]string{"one 18:30 19:00 Sitcom#S01E05", "one 18:30 19:00 NEU: Sitcom#S01E05"},
			[]string{"one 19:00 19:30 Sitcom#S01E05"},
			"18:58:00-19:40:00", ""},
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
		first, second string // after the start
		joins         bool
	}{
		"marked as new":  {"19:00 Sitcom|Bob loses his keys.", "19:00 NEU: Sitcom|Bob loses his keys.", true},
		"without a text": {"19:00 Sitcom", "19:00 NEU: Sitcom", true},
		"another number": {"19:00 Sitcom (1)", "19:00 Sitcom (2)", false},
		"another show":   {"19:00 Sitcom", "19:00 Soap", false},
		"longer":         {"19:00 Sitcom", "19:30 LIVE: Sitcom", false},
		"a repeat":       {"19:00 Sitcom", "19:00 Sitcom (Wh.)", false},
	} {
		t.Run(name, func(t *testing.T) {
			onBench(t, func(b *bench) {
				b.guide("one 18:30 "+test.first, "one 18:30 "+test.second)
				title, _, _ := strings.Cut(test.first[6:], "|")
				r := b.book("One 18:30 " + title)
				title, _, _ = strings.Cut(test.second[6:], "|")
				o, created := b.books(auth.Admin, Request{ChannelID: b.channels["One"], Programme: &ProgrammeRef{b.at("18:30"), title}})
				if created == test.joins || (o.ID == r.ID) != test.joins {
					t.Errorf("created %v", created)
				}
			})
		})
	}
}

// Of two that have swapped, only one can be recognised: the other one is where
// that isn't.
func TestFollowsBothThatSwapped(t *testing.T) {
	onBench(t, func(b *bench) {
		b.set(func(c *config.Recording) { c.MaxConcurrent = 2 })
		b.guide("one 18:00 18:30 Sitcom|Alice moves in.", "one 18:30 19:00 Sitcom")
		first, second := b.book("One 18:00 Sitcom"), b.book("One 18:30 Sitcom")
		b.guide("one 18:00 18:30 Sitcom", "one 18:30 19:00 Sitcom|Alice moves in.")
		b.goTo("00:02")
		b.window(first, "18:28:00-19:10:00")
		b.window(second, "17:58:00-18:40:00")
	})
}

// The place where one was goes to another that can be recognised.
func TestLeavesItsPlaceToAnother(t *testing.T) {
	onBench(t, func(b *bench) {
		b.set(func(c *config.Recording) { c.MaxConcurrent = 3 })
		b.guide("one 18:00 18:30 Sitcom", "one 18:30 19:00 Film", "one 19:00 19:30 Sitcom|Bob loses his keys.")
		r := b.book("One 18:00 Sitcom")
		b.guide("one 18:00 18:15 Sitcom|Bob loses his keys.", "one 18:15 18:45 Sitcom", "one 18:45 19:15 Film")
		b.goTo("00:02")
		b.window(r, "18:13:00-18:55:00")
	})
}

// Nobody is joined to a recording whose programme is gone.
func TestJoinsNothingThatIsGone(t *testing.T) {
	onBench(t, func(b *bench) {
		b.set(func(c *config.Recording) { c.MaxConcurrent = 3 })
		b.guide("one 18:00 18:30 Sitcom", "one 18:30 19:00 Sitcom|Bob loses his keys.")
		r := b.book("One 18:00 Sitcom")
		b.guide("one 18:00 18:30 Sitcom|Bob loses his keys.")
		if o, created := b.books(auth.Admin, Request{ChannelID: b.channels["One"], Programme: &ProgrammeRef{b.at("18:00"), "Sitcom"}}); !created || o.ID == r.ID {
			t.Error("joined another episode")
		}
	})
}

// A guide can say later which of two it is.
func TestJoinsByWhatTheGuideSaysNow(t *testing.T) {
	onBench(t, func(b *bench) {
		b.set(func(c *config.Recording) { c.MaxConcurrent = 2 })
		b.guide("one 18:30 19:00 Sitcom")
		r := b.book("One 18:30 Sitcom")
		b.guide("one 18:30 19:00 Sitcom#S01E01", "one 18:30 19:00 NEU: Sitcom#S01E02")
		if o, created := b.books(auth.Admin, Request{ChannelID: b.channels["One"], Programme: &ProgrammeRef{b.at("18:30"), "NEU: Sitcom"}}); !created || o.ID == r.ID {
			t.Error("joined another episode")
		}
	})
}

// A block that is late twice: what was there in between is gone from the guide.
func TestFollowsTwice(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 00:00 00:30 News", "one 00:30 01:00 Sitcom", "one 01:00 01:30 Sitcom", "one 01:30 02:00 Sitcom", "one 02:00 04:00 Film")
		r := b.book("One 01:30 Sitcom")
		b.goTo("00:20")
		b.guide("one 00:00 00:40 News", "one 00:40 01:10 Sitcom", "one 01:10 01:40 Sitcom", "one 01:40 02:10 Sitcom", "one 02:10 04:10 Film")
		b.goTo("01:12")
		b.window(r, "01:38:00-02:20:00")
		b.guide("one 00:00 00:50 News", "one 00:50 01:20 Sitcom", "one 01:20 01:50 Sitcom", "one 01:50 02:20 Sitcom", "one 02:20 04:20 Film")
		b.goTo("01:14")
		b.window(r, "01:48:00-02:30:00")
	})
}

// A repeat where the programme once was isn't it, if it has begun elsewhere.
func TestRunningIgnoresItsOldPlace(t *testing.T) {
	r := &Recording{Programme: &Programme{}}
	p := func(start, end int) library.Programme {
		return library.Programme{Title: "Sitcom", Start: day.Add(time.Duration(start) * time.Minute), End: day.Add(time.Duration(end) * time.Minute)}
	}
	ps := []library.Programme{p(60, 90)}
	r.Told = remember(ps, &ps[0])
	before, at := r.booked()
	last := day.Add(time.Hour)
	if i, ambiguous := before.find(at, read([]library.Programme{p(30, 60), p(60, 90)}), func(e entry) bool { return e.Start.Before(last) }); i != 0 || ambiguous {
		t.Errorf("%d, %v", i, ambiguous)
	}
}

// Where a programme was that is gone, another episode isn't it.
func TestJoinsNoOtherEpisode(t *testing.T) {
	onBench(t, func(b *bench) {
		b.set(func(c *config.Recording) { c.MaxConcurrent = 2 })
		b.guide("one 18:00 18:30 Sitcom|Alice moves in.", "one 18:30 19:00 Sitcom|Bob loses his keys.")
		r := b.book("One 18:30 Sitcom")
		b.guide("one 18:00 18:30 Special", "one 18:30 19:00 Sitcom|Alice moves in.")
		if o, created := b.books(auth.Admin, Request{ChannelID: b.channels["One"], Programme: &ProgrammeRef{b.at("18:30"), "Sitcom"}}); !created || o.ID == r.ID {
			t.Error("joined another episode")
		}
	})
}

// What the recording wouldn't follow isn't joined to it.
func TestJoinsOnlyWhatItFollows(t *testing.T) {
	onBench(t, func(b *bench) {
		b.set(func(c *config.Recording) { c.MaxConcurrent = 2 })
		b.guide("one 18:30 19:00 Sitcom")
		r := b.book("One 18:30 Sitcom")
		b.guide("one 18:30 19:00 NEW: Sitcom")
		if o, created := b.books(auth.Admin, Request{ChannelID: b.channels["One"], Programme: &ProgrammeRef{b.at("18:30"), "NEW: Sitcom"}}); !created || o.ID == r.ID {
			t.Error("joined what it can't follow")
		}
	})
}

// An old booking has no length to compare: only the distance counts.
func TestOldBookingIgnoresLengths(t *testing.T) {
	p := func(start, end int) library.Programme {
		return library.Programme{Title: "News", Start: day.Add(time.Duration(start) * time.Minute), End: day.Add(time.Duration(end) * time.Minute)}
	}
	r := &Recording{Programme: &Programme{}, GuideStart: day.Add(time.Hour)}
	r.Programme.Title = "News"
	before, at := r.booked()
	if i, ambiguous := before.find(at, read([]library.Programme{p(70, 100), p(120, 121)}), func(entry) bool { return true }); i != 0 || ambiguous {
		t.Errorf("%d, %v", i, ambiguous)
	}
}

// An old booking that the guide has moved stays where that was.
func TestFollowsAnOldBookingFromThere(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 18:00 18:30 News")
		r := b.book("One 18:00 News")
		if _, err := b.st.DB().ExecContext(b.Context(), `UPDATE recordings SET programme = json_remove(programme, '$.told')`); err != nil {
			t.Fatal(err)
		}
		b.guide("one 18:40 19:10 News")
		b.goTo("00:02")
		b.guide("one 17:40 18:10 News", "one 18:40 19:20 News")
		b.goTo("00:04")
		b.window(r, "18:38:00-19:30:00")
	})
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
