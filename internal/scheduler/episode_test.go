package scheduler

import (
	"strings"
	"testing"

	"github.com/ralph/fibre-recorder/internal/auth"
)

// A block of episodes that moves by one place.
func TestFollowsTheEpisode(t *testing.T) {
	for name, test := range map[string]struct {
		before, after []string
		window        string
	}{
		"by text": {
			[]string{"one 18:00 18:30 Sitcom|Alice moves in.", "one 18:30 19:00 Sitcom|Bob loses his keys.", "one 19:00 19:30 Sitcom|Carol learns to drive."},
			[]string{"one 18:30 19:00 Sitcom|Alice moves in.", "one 19:00 19:30 Sitcom|Bob loses his keys.", "one 19:30 20:00 Sitcom|Carol learns to drive."},
			"18:58:00-19:40:00"},
		"one text for all stays at its time": {
			[]string{"one 18:00 18:30 Sitcom|Funny.", "one 18:30 19:00 Sitcom|Funny.", "one 19:00 19:30 Sitcom|Funny."},
			[]string{"one 18:00 18:30 Sitcom|Alice moves in.", "one 18:30 19:00 Sitcom|Bob loses his keys.", "one 19:00 19:30 Sitcom|Funny."},
			"18:28:00-19:10:00"},
		"a corrected text stays at its time": {
			[]string{"one 18:00 18:30 Sitcom|Alice moves in.", "one 18:30 19:00 Sitcom|Bob loses his keys."},
			[]string{"one 18:00 18:30 Sitcom|Alice moves in.", "one 18:30 19:00 Sitcom|Bob loses his keys again."},
			"18:28:00-19:10:00"},
		"the title is written in another way": {
			[]string{"one 18:30 19:00 Cat &amp; Dog|Bob loses his keys."},
			[]string{"one 19:00 19:30 LIVE: Cat und Dog|Bob loses his keys."},
			"18:58:00-19:40:00"},
		"a marked repeat isn't it": {
			[]string{"one 18:30 19:00 Sitcom|Bob loses his keys."},
			[]string{"one 20:30 21:00 Sitcom (Wh.)|Bob loses his keys."},
			"18:28:00-19:10:00"},
		"nor an episode with another number": {
			[]string{"one 18:30 19:00 Sitcom"},
			[]string{"one 18:30 19:00 Sitcom (5)", "one 19:30 20:00 Sitcom"},
			"19:28:00-20:10:00"},
	} {
		t.Run(name, func(t *testing.T) {
			onBench(t, func(b *bench) {
				b.guide(test.before...)
				title := "Sitcom"
				if name == "the title is written in another way" {
					title = "Cat & Dog"
				}
				r := b.book("One 18:30 " + title)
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

// A booking from before episodes were recognised is followed by title and time,
// and its number.
func TestFollowsAnOldBooking(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 18:30 19:00 Sitcom|Bob loses his keys.", "two 18:30 19:00 Soap#S01E05")
		sitcom, soap := b.book("One 18:30 Sitcom"), b.book("Two 18:30 Soap")
		b.stop()
		if _, err := b.st.DB().ExecContext(b.Context(), `UPDATE recordings SET programme = json_remove(programme, '$.known')`); err != nil {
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
func TestKnownStaysInside(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 18:30 19:00 Sitcom|Bob loses his keys.")
		r, _ := b.get(b.book("One 18:30 Sitcom"))
		if r.Known.Text == "" {
			t.Error("nothing recognised")
		}
		if s := document(r.Programme).(string); strings.Contains(s, "known") {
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
