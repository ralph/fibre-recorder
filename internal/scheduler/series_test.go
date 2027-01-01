package scheduler

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ralph/fibre-recorder/internal/auth"
	"github.com/ralph/fibre-recorder/internal/config"
	"github.com/ralph/fibre-recorder/internal/series"
)

// sitcom is the guide of most of these tests.
var sitcom = []string{"one 18:30 19:00 Sitcom#S01E01", "one 19:00 19:30 News", "one 19:30 20:00 Sitcom#S01E02", "one 21:00 21:30 Sitcom#S01E01"}

// wants has somebody make a rule from a programme, "One 18:30 Sitcom".
func (b *bench) wants(by, programme string, change ...func(*SeriesRequest)) *Series {
	b.Helper()
	channel, p := b.programme(programme)
	req := SeriesRequest{ChannelID: channel, Programme: p, Zone: "UTC"}
	for _, c := range change {
		c(&req)
	}
	r, _, err := b.s.CreateSeries(b.Context(), by, req)
	if err != nil {
		b.Fatal(err)
	}
	synctest.Wait()
	return r
}

func around(minute int, days ...time.Weekday) func(*SeriesRequest) {
	return func(r *SeriesRequest) { c := series.Clock(minute); r.At, r.Days = &c, days }
}

// booked is what is scheduled: "One 18:30 Sitcom|…".
func (b *bench) booked() string {
	b.Helper()
	synctest.Wait()
	all, err := b.s.List(b.Context(), auth.Admin, Filter{Statuses: []Status{StatusScheduled}}, "", 1000)
	if err != nil {
		b.Fatal(err)
	}
	slices.SortFunc(all, byStart)
	var out []string
	for _, r := range all {
		out = append(out, r.ChannelName+" "+r.Start.Format("15:04")+" "+r.Title)
	}
	return strings.Join(out, "|")
}

func (b *bench) isBooked(want string) {
	b.Helper()
	if got := b.booked(); got != want {
		b.Errorf("booked %q, want %q", got, want)
	}
}

// next is a new guide, and the scheduler has looked at it.
func (b *bench) next(programmes ...string) {
	b.Helper()
	b.guide(programmes...)
	time.Sleep(lookEvery)
	synctest.Wait()
}

// coming is why the showings ahead are recorded or not: "18:30 record|…".
func (b *bench) coming(by string, r *Series) string {
	b.Helper()
	_, all, _, err := b.s.GetSeries(b.Context(), by, r.ID)
	if err != nil {
		b.Fatal(err)
	}
	var out []string
	for _, c := range all {
		if (c.RecordingID != "") != (c.Reason == series.Record) {
			b.Errorf("%v %s has recording %q", c.Start, c.Reason, c.RecordingID)
		}
		out = append(out, c.Start.Format("15:04")+" "+string(c.Reason))
	}
	return strings.Join(out, "|")
}

// only is the one scheduled recording that starts then.
func (b *bench) only(start string) *Recording {
	b.Helper()
	all, err := b.s.List(b.Context(), auth.Admin, Filter{}, "", 1000)
	if err != nil {
		b.Fatal(err)
	}
	all = slices.DeleteFunc(all, func(r *Recording) bool { return !r.Start.Equal(b.at(start)) })
	if len(all) != 1 {
		b.Fatalf("%d recordings at %s", len(all), start)
	}
	return all[0]
}

func TestSeriesBooks(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide(sitcom...)
		r := b.wants(auth.Admin, "One 18:30 Sitcom")
		b.isBooked("One 18:30 Sitcom|One 19:30 Sitcom")
		if got := b.coming(auth.Admin, r); got != "18:30 record|19:30 record|21:00 repeat" {
			t.Error(got)
		}
		if r.Title != "Sitcom" || r.Scheduled != 2 || !r.NextStart.Equal(b.at("18:30")) || !r.Mine {
			t.Errorf("%+v", r)
		}
		first := b.only("18:30")
		if first.ByHand || names(first) == "" {
			t.Errorf("%+v", first)
		}
		// A new guide has one more, and one that moved.
		b.next("one 18:30 19:00 Sitcom#S01E01", "one 19:00 19:45 News", "one 19:45 20:15 Sitcom#S01E02", "one 21:00 21:30 Sitcom#S01E01", "one 22:00 22:30 Sitcom#S01E03")
		second := b.only("19:45")
		b.isBooked("One 18:30 Sitcom|One 19:45 Sitcom|One 22:00 Sitcom")
		b.crash()
		b.isBooked("One 18:30 Sitcom|One 19:45 Sitcom|One 22:00 Sitcom")
		if b.only("18:30").ID != first.ID || b.only("19:45").ID != second.ID {
			t.Error("they are new ones")
		}
	})
}

func TestSeriesMissed(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide(sitcom...)
		b.wants(auth.Admin, "One 18:30 Sitcom")
		b.dead = true
		b.goTo("19:25")
		b.isBooked("One 19:30 Sitcom|One 21:00 Sitcom")
	})
}

func TestSeriesHadStays(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide(sitcom...)
		b.wants(auth.Admin, "One 18:30 Sitcom")
		first := b.only("18:30")
		b.goTo("20:50")
		if got := b.must(first); got.Status() != StatusCompleted {
			t.Fatalf("it's %s", got.Status())
		}
		if err := b.delete(first.ID); err != nil {
			t.Fatal(err)
		}
		b.isBooked("")
		b.next(append(slices.Clone(sitcom), "one 22:00 22:30 Sitcom#S01E03", "one 23:00 23:30 Sitcom#S01E01")...)
		b.isBooked("One 22:00 Sitcom")
	})
}

func TestSeriesSkipped(t *testing.T) {
	for _, how := range []string{"cancel", "delete", "stop"} {
		t.Run(how, func(t *testing.T) {
			onBench(t, func(b *bench) {
				b.guide(sitcom...)
				b.wants(auth.Admin, "One 18:30 Sitcom")
				first := b.only("18:30")
				if how == "stop" {
					b.goTo("18:45")
				}
				var err error
				if how == "delete" {
					err = b.delete(first.ID)
				} else {
					_, err = b.s.Cancel(b.Context(), auth.Admin, first.ID)
				}
				if err != nil {
					t.Fatal(err)
				}
				b.isBooked("One 19:30 Sitcom")
				b.next(sitcom...)
				b.goTo("19:10")
				b.isBooked("One 19:30 Sitcom")
			})
		})
	}
}

func TestSeriesGone(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide(sitcom...)
		b.wants(auth.Admin, "One 18:30 Sitcom")
		b.next("one 18:30 19:00 Sitcom#S01E01") // it ends here for now
		b.isBooked("One 18:30 Sitcom|One 19:30 Sitcom")
		b.next()
		b.isBooked("One 18:30 Sitcom|One 19:30 Sitcom")
		b.next("one 18:30 19:00 Sitcom#S01E01", "one 19:30 21:00 Film", "one 21:00 21:30 Sitcom#S01E01")
		b.isBooked("One 18:30 Sitcom")
		b.next(sitcom...)
		b.isBooked("One 18:30 Sitcom|One 19:30 Sitcom")
	})
}

func TestSeriesAndHand(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide(sitcom...)
		mine := b.book("One 18:30 Sitcom")
		r := b.wants(auth.Admin, "One 18:30 Sitcom")
		b.isBooked("One 18:30 Sitcom|One 19:30 Sitcom")
		if !b.must(mine).ByHand {
			t.Error("it isn't by hand any more")
		}
		// Booked by hand what the series has: it's theirs now.
		if got, created := b.books(auth.Admin, Request{ChannelID: b.channels["One"], Programme: &ProgrammeRef{b.at("19:30"), "Sitcom"}}); created || !got.ByHand {
			t.Errorf("created: %v, %+v", created, got)
		}
		if err := b.s.DeleteSeries(b.Context(), auth.Admin, r.ID); err != nil {
			t.Fatal(err)
		}
		b.isBooked("One 18:30 Sitcom|One 19:30 Sitcom")
	})
}

func TestSeriesBeforeRule(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide(sitcom...)
		b.book("One 18:30 Sitcom")
		b.goTo("19:15")
		b.wants(auth.Admin, "One 21:00 Sitcom")
		b.isBooked("One 19:30 Sitcom")
	})
}

func TestSeriesTwoRules(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide(sitcom...)
		all := b.wants(auth.Admin, "One 18:30 Sitcom")
		early := b.wants(auth.Admin, "One 18:30 Sitcom", around(18*60+30))
		b.isBooked("One 18:30 Sitcom|One 19:30 Sitcom")
		if got := b.coming(auth.Admin, early); got != "18:30 record|19:30 other_time|21:00 other_time" {
			t.Error(got)
		}
		if err := b.s.DeleteSeries(b.Context(), auth.Admin, all.ID); err != nil {
			t.Fatal(err)
		}
		b.isBooked("One 18:30 Sitcom")
		if err := b.s.DeleteSeries(b.Context(), auth.Admin, early.ID); err != nil {
			t.Fatal(err)
		}
		b.isBooked("")
		if _, _, _, err := b.s.GetSeries(b.Context(), auth.Admin, early.ID); !errors.Is(err, ErrNoSeries) {
			t.Error(err)
		}
	})
}

func TestHandBeforeSeries(t *testing.T) {
	onBench(t, func(b *bench) {
		b.set(func(c *config.Recording) { c.MaxConcurrent = 1 })
		b.guide(append(slices.Clone(sitcom), "two 18:30 19:00 Match", "two 19:30 21:00 Film", "three 18:30 20:10 Gala")...)
		r := b.wants(auth.Admin, "One 18:30 Sitcom")
		b.isBooked("One 18:30 Sitcom|One 19:30 Sitcom")
		b.book("Two 18:30 Match")
		b.isBooked("Two 18:30 Match|One 19:30 Sitcom|One 21:00 Sitcom")
		if got := b.coming(auth.Admin, r); got != "18:30 repeat|19:30 record|21:00 record" {
			t.Error(got)
		}
		// This one doesn't fit, so the series doesn't give way either.
		_, _, err := b.s.Create(b.Context(), auth.Admin, Request{ChannelID: b.channels["Three"], Programme: &ProgrammeRef{b.at("18:30"), "Gala"}}, "")
		if conflict := new(ConflictError); !errors.As(err, &conflict) || len(conflict.Recordings) != 1 || conflict.Recordings[0].Title != "Match" {
			t.Errorf("got %v", err)
		}
		b.isBooked("Two 18:30 Match|One 19:30 Sitcom|One 21:00 Sitcom")
		// What runs already stays.
		b.goTo("19:35")
		_, _, err = b.s.Create(b.Context(), auth.Admin, Request{ChannelID: b.channels["Two"], Programme: &ProgrammeRef{b.at("19:30"), "Film"}}, "")
		if conflict := new(ConflictError); !errors.As(err, &conflict) {
			t.Errorf("got %v", err)
		}
	})
}

func TestOneIsEnough(t *testing.T) {
	onBench(t, func(b *bench) {
		b.set(func(c *config.Recording) { c.MaxConcurrent = 2 })
		b.guide("one 18:30 19:00 Sitcom#S01E01", "two 18:30 19:00 Quiz", "three 18:30 19:00 Match")
		b.wants(auth.Admin, "One 18:30 Sitcom")
		b.wants(auth.Admin, "Two 18:30 Quiz")
		b.isBooked("One 18:30 Sitcom|Two 18:30 Quiz")
		b.book("Three 18:30 Match")
		b.isBooked("One 18:30 Sitcom|Three 18:30 Match")
	})
}

func TestSeriesForPeople(t *testing.T) {
	onBench(t, func(b *bench) {
		ada, ben := b.person("ada"), b.person("ben")
		b.guide(sitcom...)
		r := b.wants(ada, "One 18:30 Sitcom")
		if same := b.wants(ben, "One 19:30 Sitcom"); same.ID != r.ID || len(same.People) != 2 {
			t.Errorf("%+v", same)
		}
		if got := names(b.only("18:30")); got != "ada ben" {
			t.Errorf("it's for %q", got)
		}
		if err := b.s.DeleteSeries(b.Context(), ada, r.ID); err != nil {
			t.Fatal(err)
		}
		b.isBooked("")
	})
}

func TestSeriesSeparate(t *testing.T) {
	onBench(t, func(b *bench) {
		ada, ben := b.person("ada"), b.person("ben")
		b.set(func(c *config.Recording) { c.Separate = true })
		b.guide(sitcom...)
		hers, his := b.wants(ada, "One 18:30 Sitcom"), b.wants(ben, "One 18:30 Sitcom")
		if hers.ID == his.ID {
			t.Fatal("they share a rule")
		}
		b.isBooked("One 18:30 Sitcom|One 19:30 Sitcom")
		if _, _, _, err := b.s.GetSeries(b.Context(), ben, hers.ID); !errors.Is(err, ErrNoSeries) {
			t.Error(err)
		}
		if all, err := b.s.ListSeries(b.Context(), ben, "", 10); err != nil || len(all) != 1 || all[0].ID != his.ID {
			t.Errorf("%v, %v", all, err)
		}
		// Ada doesn't want the first; Ben still does.
		if err := b.s.SetShowing(b.Context(), ada, hers.ID, ProgrammeRef{b.at("18:30"), "Sitcom"}, false); err != nil {
			t.Fatal(err)
		}
		if got := b.coming(ada, hers); got != "18:30 skipped|19:30 record|21:00 repeat" {
			t.Error(got)
		}
		if got := names(b.only("18:30")); got != "ben" {
			t.Errorf("it's for %q", got)
		}
		if err := b.s.DeleteSeries(b.Context(), ada, hers.ID); err != nil {
			t.Fatal(err)
		}
		b.isBooked("One 18:30 Sitcom|One 19:30 Sitcom")
		if got := names(b.only("19:30")); got != "ben" {
			t.Errorf("it's for %q", got)
		}
	})
}

func TestUpdateSeries(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide(sitcom...)
		r := b.wants(auth.Admin, "One 18:30 Sitcom")
		first := b.only("18:30")
		change := func(c SeriesChange, want string) {
			t.Helper()
			if _, err := b.s.UpdateSeries(b.Context(), auth.Admin, r.ID, c); err != nil {
				t.Fatal(err)
			}
			b.isBooked(want)
		}
		half, yes, no := series.Clock(18*60+30), true, false
		change(SeriesChange{At: &half}, "One 18:30 Sitcom")
		change(SeriesChange{AnyTime: true}, "One 18:30 Sitcom|One 19:30 Sitcom")
		change(SeriesChange{Repeats: &yes}, "One 18:30 Sitcom|One 19:30 Sitcom|One 21:00 Sitcom")
		change(SeriesChange{Repeats: &no}, "One 18:30 Sitcom|One 19:30 Sitcom")
		if b.only("18:30").ID != first.ID {
			t.Error("it's a new one")
		}
		other := b.t0.Weekday() + 1
		change(SeriesChange{At: &half, Days: &[]time.Weekday{other % 7}}, "")
	})
}

func TestSetShowing(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide(sitcom...)
		r := b.wants(auth.Admin, "One 18:30 Sitcom")
		set := func(start string, record bool) {
			t.Helper()
			if err := b.s.SetShowing(b.Context(), auth.Admin, r.ID, ProgrammeRef{b.at(start), "Sitcom"}, record); err != nil {
				t.Fatal(err)
			}
		}
		set("21:00", true)
		set("19:30", false)
		b.isBooked("One 18:30 Sitcom|One 21:00 Sitcom")
		if !b.only("21:00").ByHand {
			t.Error("it isn't by hand")
		}
		b.next("one 18:30 19:15 Sitcom#S01E01", "one 19:15 19:45 News", "one 19:45 20:15 Sitcom#S01E02", "one 21:15 21:45 Sitcom#S01E01")
		b.isBooked("One 18:30 Sitcom|One 21:15 Sitcom")
		if got := b.coming(auth.Admin, r); got != "18:30 record|19:45 skipped|21:15 record" {
			t.Error(got)
		}
		set("19:45", true)
		b.isBooked("One 18:30 Sitcom|One 19:45 Sitcom|One 21:15 Sitcom")
		if err := b.s.SetShowing(b.Context(), auth.Admin, r.ID, ProgrammeRef{b.at("19:15"), "News"}, true); !errors.Is(err, ErrInvalid) {
			t.Error(err)
		}
		if err := b.s.SetShowing(b.Context(), auth.Admin, r.ID, ProgrammeRef{b.at("23:15"), "Sitcom"}, true); !errors.Is(err, ErrNoProgramme) {
			t.Error(err)
		}
	})
}

func TestSeriesRequests(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 20:15 21:45 Detectives: The Key", "one 22:00 22:30 Sitcom")
		for name, change := range map[string]func(*SeriesRequest){
			"no zone":    func(r *SeriesRequest) { r.Zone = "" },
			"wrong zone": func(r *SeriesRequest) { r.Zone = "Nowhere/Town" },
			"days only":  func(r *SeriesRequest) { r.Days = []time.Weekday{time.Monday} },
			"no time":    around(24 * 60),
			"no day":     func(r *SeriesRequest) { around(20 * 60)(r); r.Days = []time.Weekday{7} },
			"less a day": func(r *SeriesRequest) { around(20 * 60)(r); r.Days = []time.Weekday{-1} },
			"no family":  func(r *SeriesRequest) { r.Family, r.Programme = true, ProgrammeRef{b.at("22:00"), "Sitcom"} },
			"padding":    func(r *SeriesRequest) { d := 3 * time.Hour; r.PaddingAfter = &d },
		} {
			req := SeriesRequest{ChannelID: b.channels["One"], Programme: ProgrammeRef{b.at("20:15"), "Detectives: The Key"}, Zone: "Europe/Berlin"}
			change(&req)
			if _, _, err := b.s.CreateSeries(b.Context(), auth.Admin, req); !errors.Is(err, ErrInvalid) {
				t.Errorf("%s: %v", name, err)
			}
		}
		r := b.wants(auth.Admin, "One 20:15 Detectives: The Key", func(r *SeriesRequest) { r.Family = true })
		if r.Title != "Detectives" || r.Rule.Evening == nil || *r.Rule.Evening != 20*60+15 {
			t.Errorf("%+v", r)
		}
		b.isBooked("One 20:15 Detectives: The Key")
	})
}

func TestSeriesLeavesRoom(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide(sitcom...)
		b.stop()
		for i := range seriesLimit {
			b.fill(i)
		}
		b.start()
		r := b.wants(auth.Admin, "One 18:30 Sitcom")
		if got := b.coming(auth.Admin, r); got != "18:30 in_the_way|19:30 in_the_way|21:00 in_the_way" {
			t.Error(got)
		}
		b.book("One 18:30 Sitcom")
	})
}

// fill books something far away, straight in the database.
func (b *bench) fill(i int) {
	b.Helper()
	start := b.t0.Add(time.Duration(i+48) * 24 * time.Hour)
	r := &Recording{ID: fmt.Sprintf("00000000-0000-7000-8000-%012d", i), Origin: Manual, Title: "Filler", ChannelID: b.channels["Two"], ChannelName: "Two",
		Start: start, End: start.Add(time.Hour), AskedAt: b.t0, EffectiveStart: start, EffectiveEnd: start.Add(time.Hour), State: StateScheduled, CreatedAt: b.t0, UpdatedAt: b.t0}
	if err := b.s.tx(b.Context(), func(tx *sql.Tx) error {
		return errors.Join(insert(b.Context(), tx, r), want(b.Context(), tx, r.ID, auth.Admin, true))
	}); err != nil {
		b.Fatal(err)
	}
}

// What can happen to a series, in every order: no episode is booked twice,
// what is by hand stays, and a second look changes nothing.
func TestExploreSeries(t *testing.T) {
	guides := map[string][]string{
		"first": sitcom,
		"moved": {"one 18:30 19:10 Sitcom#S01E01", "one 19:10 19:40 News", "one 19:40 20:10 Sitcom#S01E02", "one 21:20 21:50 Sitcom#S01E01", "one 22:00 22:30 Sitcom#S01E03"},
		"other": {"one 18:30 19:00 Film", "one 19:30 20:00 Sitcom#S01E02", "one 21:00 21:30 Sitcom#S01E01"},
		"empty": {},
	}
	ops := []string{"first", "moved", "other", "empty", "crash", "hand", "cancel", "delete", "new rule", "end rule", "change", "wait", "dead"}
	if os.Getenv(explorer) != "" { // longer ones, of what matters most
		ops = []string{"moved", "other", "hand", "cancel", "new rule", "end rule", "change", "wait"}
	}
	sequences(t, ops, func(b *bench, path []string) {
		b.set(func(c *config.Recording) { c.MaxConcurrent = 1 })
		b.guide(sitcom...)
		b.wants(auth.Admin, "One 18:30 Sitcom")
		hand := map[string]bool{}
		for _, op := range path {
			rules, err := b.s.ListSeries(b.Context(), auth.Admin, "", 10)
			if err != nil {
				b.Fatal(err)
			}
			all, err := b.s.List(b.Context(), auth.Admin, Filter{Statuses: []Status{StatusScheduled}}, "", 100)
			if err != nil {
				b.Fatal(err)
			}
			switch op {
			case "crash":
				b.crash()
			case "hand":
				// On another channel, so a series has to give way.
				r, _, err := b.s.Create(b.Context(), auth.Admin, Request{ChannelID: b.channels["Two"], Start: b.at("19:30"), End: b.at("20:00")}, "")
				if conflict := new(ConflictError); err != nil && !errors.As(err, &conflict) && !errors.Is(err, ErrInvalid) {
					b.Error(err)
				}
				if r != nil {
					hand[r.ID] = true
				}
			case "cancel", "delete":
				if len(all) == 0 {
					continue
				}
				if op == "cancel" {
					_, err = b.s.Cancel(b.Context(), auth.Admin, all[0].ID)
				} else {
					err = b.delete(all[0].ID)
				}
				if err != nil {
					b.Error(err)
				}
				delete(hand, all[0].ID)
			case "new rule":
				c := series.Clock(19*60 + 30)
				_, _, err := b.s.CreateSeries(b.Context(), auth.Admin, SeriesRequest{ChannelID: b.channels["One"], Programme: ProgrammeRef{b.at("19:30"), "Sitcom"}, At: &c, Zone: "UTC"})
				if err != nil && !errors.Is(err, ErrNoProgramme) && !errors.Is(err, ErrInvalid) {
					b.Error(err)
				}
			case "end rule":
				if len(rules) > 0 {
					err = b.s.DeleteSeries(b.Context(), auth.Admin, rules[0].ID)
				}
			case "change":
				if len(rules) > 0 {
					c := series.Clock(21 * 60)
					_, err = b.s.UpdateSeries(b.Context(), auth.Admin, rules[0].ID, SeriesChange{At: &c})
				}
			case "wait":
				if time.Since(b.t0) < 18*time.Hour {
					b.skipTo("18:20")
					b.goTo("19:15")
				}
			case "dead":
				b.mu.Lock()
				b.dead = !b.dead
				b.mu.Unlock()
			default:
				b.guide(guides[op]...)
			}
			if err != nil {
				b.Errorf("%s: %v", op, err)
			}
			time.Sleep(2 * lookEvery)
			synctest.Wait()
			b.checkSeries(op, hand)
		}
	})
}

// checkSeries is what has to be true at any time.
func (b *bench) checkSeries(op string, hand map[string]bool) {
	b.Helper()
	before := b.booked()
	all, err := b.s.List(b.Context(), auth.Admin, Filter{Statuses: []Status{StatusScheduled}}, "", 100)
	if err != nil {
		b.Fatal(err)
	}
	has := map[string]bool{}
	for _, r := range all {
		if r.Programme != nil {
			if key := r.Programme.Title + r.Programme.Episode; has[key] && !r.ByHand {
				b.Errorf("after %s, an episode is booked twice: %s", op, before)
			} else {
				has[key] = true
			}
		}
		if !r.ByHand {
			var n int
			if err := b.st.DB().QueryRow(`SELECT count(*) FROM series_episodes WHERE recording_id = ? AND state = 'planned'`, r.ID).Scan(&n); err != nil || n == 0 {
				b.Errorf("after %s, nobody wants %s: %v", op, r.Title, err)
			}
		}
	}
	for id := range hand {
		if b.sees(auth.Admin, &Recording{ID: id}) == nil {
			b.Errorf("after %s, a booking by hand is gone", op)
		}
	}
	b.s.series.Store(true)
	b.s.poke()
	if again := b.booked(); again != before {
		b.Errorf("after %s, a second look changes %s to %s", op, before, again)
	}
	if strings.Contains(b.logs.String(), "can't be looked after") {
		b.Errorf("after %s, a series failed", op)
	}
}

// Who wants a recording only because of a series doesn't hold it.
func TestHandAndSeriesOfOthers(t *testing.T) {
	onBench(t, func(b *bench) {
		ada, ben := b.person("ada"), b.person("ben")
		b.set(func(c *config.Recording) { c.Separate = true })
		b.guide(sitcom...)
		channel, p := b.programme("One 18:30 Sitcom")
		r, _ := b.books(ada, Request{ChannelID: channel, Programme: &p})
		his := b.wants(ben, "One 18:30 Sitcom")
		if got := b.must(r); names(got) != "ada ben" || !got.ByHand {
			t.Errorf("%+v", got)
		}
		if err := b.s.DeleteSeries(b.Context(), ben, his.ID); err != nil {
			t.Fatal(err)
		}
		b.isBooked("One 18:30 Sitcom")
		if got := names(b.must(r)); got != "ada" {
			t.Errorf("it's for %q", got)
		}
		his = b.wants(ben, "One 18:30 Sitcom")
		if _, err := b.s.Delete(b.Context(), ada, r.ID); err != nil {
			t.Fatal(err)
		}
		if got := b.must(r); names(got) != "ben" || got.ByHand {
			t.Errorf("%+v", got)
		}
		if err := b.s.DeleteSeries(b.Context(), ben, his.ID); err != nil {
			t.Fatal(err)
		}
		b.isBooked("")
	})
}

// A rule that has changed calls off what is at another time, also if the guide
// has nothing just now.
func TestUpdateSeriesWithoutGuide(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide(sitcom...)
		r := b.wants(auth.Admin, "One 18:30 Sitcom")
		b.next()
		half := series.Clock(18*60 + 30)
		if _, err := b.s.UpdateSeries(b.Context(), auth.Admin, r.ID, SeriesChange{At: &half}); err != nil {
			t.Fatal(err)
		}
		b.isBooked("One 18:30 Sitcom")
	})
}

func TestSeriesZones(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide(sitcom...)
		utc := b.wants(auth.Admin, "One 18:30 Sitcom", around(18*60+30))
		other := b.wants(auth.Admin, "One 18:30 Sitcom", around(18*60+30), func(r *SeriesRequest) { r.Zone = "Asia/Tokyo" })
		if utc.ID == other.ID {
			t.Error("they are the same rule")
		}
	})
}

// Only a whole episode counts as recorded, and one that is being recorded
// counts, too.
func TestSeriesDuringRecording(t *testing.T) {
	for how, want := range map[string]string{"programme": "One 19:30 Sitcom", "now": "One 19:30 Sitcom|One 21:00 Sitcom"} {
		for _, when := range []string{"18:50", "19:15"} {
			t.Run(how+" "+when, func(t *testing.T) {
				onBench(t, func(b *bench) {
					b.guide(sitcom...)
					if how == "programme" {
						b.book("One 18:30 Sitcom")
					} else {
						b.goTo("18:40")
						b.create(Request{ChannelID: b.channels["One"], Now: true, Duration: 5 * time.Minute})
					}
					b.goTo(when)
					b.wants(auth.Admin, "One 19:30 Sitcom")
					b.isBooked(want)
					b.goTo("19:20")
					b.isBooked(want)
				})
			})
		}
	}
}

// What had no room before doesn't keep anybody from changing the one in its
// way.
func TestUpdateInTheWay(t *testing.T) {
	onBench(t, func(b *bench) {
		b.set(func(c *config.Recording) { c.MaxConcurrent = 1 })
		b.guide("one 18:30 19:30 Film", "two 19:30 20:30 Match")
		film := b.book("One 18:30 Film")
		b.book("Two 19:30 Match")
		b.goTo("18:45")
		b.next("one 18:30 19:30 Film", "two 19:00 20:00 Match")
		end := b.at("19:35")
		if _, err := b.s.Update(b.Context(), auth.Admin, film.ID, Change{End: &end}); err != nil {
			t.Error(err)
		}
	})
}

// A start that the guide corrects while the episode is on isn't a second
// showing, which would make its text the show's.
func TestSeriesCorrectedStart(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 18:30 19:00 Sitcom|Ann leaves", "one 19:30 20:00 Film")
		b.wants(auth.Admin, "One 18:30 Sitcom")
		b.goTo("18:31")
		b.s.series.Store(true) // as after any change
		b.goTo("18:40")
		b.next("one 18:35 19:05 Sitcom|Ann leaves", "one 19:30 20:00 Film", "one 21:00 21:30 Sitcom|Ann leaves")
		b.goTo("19:20")
		b.isBooked("")
	})
}

// The guide may have a programme twice, with two titles.
func TestUpdateSeriesTwoTitles(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 18:30 19:00 Sitcom#S01E01", "one 18:30 19:00 Sitcom (Neu)#S01E01")
		r := b.wants(auth.Admin, "One 18:30 Sitcom", func(r *SeriesRequest) { r.Repeats = true })
		first := b.only("18:30")
		if got := b.coming(auth.Admin, r); got != "18:30 record|18:30 record" {
			t.Error(got)
		}
		again := func() (n int) {
			b.next("one 18:30 19:00 Sitcom#S01E01", "one 18:30 19:00 Sitcom (Neu)#S01E01")
			if err := b.st.DB().QueryRow(`SELECT count(*) FROM series_episodes`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		if one, two := again(), again(); one != two {
			t.Errorf("%d episodes, then %d", one, two)
		}
		no := false
		if _, err := b.s.UpdateSeries(b.Context(), auth.Admin, r.ID, SeriesChange{Repeats: &no}); err != nil {
			t.Fatal(err)
		}
		if got := b.sees(auth.Admin, first); got == nil || got.State != StateScheduled {
			t.Errorf("it's called off: %+v", got)
		}
	})
}

// A booking with times of its own is the episode, too.
func TestSeriesAndOwnTimes(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide(sitcom...)
		mine := b.book("One 18:30 Sitcom")
		end := b.at("19:10")
		if _, err := b.s.Update(b.Context(), auth.Admin, mine.ID, Change{End: &end}); err != nil {
			t.Fatal(err)
		}
		b.wants(auth.Admin, "One 18:30 Sitcom")
		b.isBooked("One 18:30 Sitcom|One 19:30 Sitcom")
	})
}

// Two people can have one rule if everybody got their own only later. What one
// of them gives up, the other still wants.
func TestSharedRuleThenSeparate(t *testing.T) {
	onBench(t, func(b *bench) {
		ada, ben := b.person("ada"), b.person("ben")
		b.guide(sitcom...)
		r := b.wants(ada, "One 18:30 Sitcom")
		b.wants(ben, "One 18:30 Sitcom")
		b.set(func(c *config.Recording) { c.Separate = true })
		if _, err := b.s.Delete(b.Context(), ada, b.only("18:30").ID); err != nil {
			t.Fatal(err)
		}
		if got := b.coming(ben, r); got != "18:30 record|19:30 record|21:00 repeat" {
			t.Error(got)
		}
		set := func(record bool) {
			t.Helper()
			if err := b.s.SetShowing(b.Context(), ada, r.ID, ProgrammeRef{b.at("18:30"), "Sitcom"}, record); err != nil {
				t.Error(err)
			}
		}
		set(false) // once more: it's only Ben's
		if got := names(b.only("18:30")); got != "ben" {
			t.Errorf("it's for %q", got)
		}
		set(true)
		if got := names(b.only("18:30")); got != "ada ben" {
			t.Errorf("it's for %q", got)
		}
		set(false)
		title := "Mine"
		if _, err := b.s.UpdateSeries(b.Context(), ben, r.ID, SeriesChange{Title: &title}); !errors.Is(err, ErrState) {
			t.Error(err)
		}
		if err := b.s.DeleteSeries(b.Context(), ada, r.ID); err != nil {
			t.Fatal(err)
		}
		b.isBooked("One 18:30 Sitcom|One 19:30 Sitcom")
		if err := b.s.DeleteSeries(b.Context(), ben, r.ID); err != nil {
			t.Fatal(err)
		}
		b.isBooked("")
	})
}

// What was skipped is the episode, not its place in the guide.
func TestSkippedIsReplaced(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide(sitcom...)
		r := b.wants(auth.Admin, "One 18:30 Sitcom")
		if err := b.s.SetShowing(b.Context(), auth.Admin, r.ID, ProgrammeRef{b.at("19:30"), "Sitcom"}, false); err != nil {
			t.Fatal(err)
		}
		b.isBooked("One 18:30 Sitcom")
		b.next("one 18:30 19:00 Sitcom#S01E01", "one 19:00 19:30 News", "one 19:30 20:00 Sitcom#S01E05", "one 21:00 21:30 Sitcom#S01E01")
		b.isBooked("One 18:30 Sitcom|One 19:30 Sitcom")
	})
}

// A showing that somebody asks for stays, also if the series had it already.
func TestSetShowingKeeps(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide(sitcom...)
		r := b.wants(auth.Admin, "One 18:30 Sitcom")
		if err := b.s.SetShowing(b.Context(), auth.Admin, r.ID, ProgrammeRef{b.at("19:30"), "Sitcom"}, true); err != nil {
			t.Fatal(err)
		}
		if err := b.s.DeleteSeries(b.Context(), auth.Admin, r.ID); err != nil {
			t.Fatal(err)
		}
		b.isBooked("One 19:30 Sitcom")
	})
}

// A series gets its padding also where somebody has booked before, as far as
// there's room.
func TestSeriesPadding(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide(sitcom...)
		channel, p := b.programme("One 18:30 Sitcom")
		none, ten := time.Duration(0), 10*time.Minute
		b.create(Request{ChannelID: channel, Programme: &p, PaddingBefore: &none, PaddingAfter: &none})
		b.wants(auth.Admin, "One 18:30 Sitcom", func(r *SeriesRequest) { r.PaddingBefore, r.PaddingAfter = &none, &ten })
		if got := b.only("18:30"); got.PaddingBefore != 0 || got.PaddingAfter != ten {
			t.Errorf("padding %s, %s", got.PaddingBefore, got.PaddingAfter)
		}
	})
}

// A rule that had a time still knows an evening show's place without it.
func TestEveningAfterTime(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 11:00 12:30 Big Film", "one 20:15 21:45 Big Film")
		r := b.wants(auth.Admin, "One 20:15 Big Film", around(20*60+15))
		if _, err := b.s.UpdateSeries(b.Context(), auth.Admin, r.ID, SeriesChange{AnyTime: true}); err != nil {
			t.Fatal(err)
		}
		if got := b.coming(auth.Admin, r); got != "11:00 probably_repeat|20:15 record" {
			t.Error(got)
		}
	})
}
