package scheduler

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

var day = time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)

// at is a time of the day: "20:15" or "20:15:30".
func at(s string) time.Time {
	if strings.Count(s, ":") == 1 {
		s += ":00"
	}
	d, err := time.Parse(time.TimeOnly, s)
	if err != nil {
		panic(err)
	}
	return day.Add(time.Duration(d.Hour())*time.Hour + time.Duration(d.Minute())*time.Minute + time.Duration(d.Second())*time.Second)
}

// booked is a recording with the usual padding. Its playlist is the first
// letter of the id.
func booked(id, start, end string) *Recording {
	r := &Recording{ID: id, State: StateScheduled, Origin: FromProgramme, Start: at(start), End: at(end), PaddingBefore: 2 * time.Minute, PaddingAfter: 10 * time.Minute, playlist: id[:1]}
	r.EffectiveStart, r.EffectiveEnd = r.wants()
	return r
}

func with(r *Recording, change func(*Recording)) *Recording { change(r); return r }

func running(r *Recording) *Recording { r.State = StateRecording; return r }
func ending(r *Recording) *Recording  { r.State = StateEnding; return r }
func limited(r *Recording) *Recording { r.limit = 1; return r }

func TestPlan(t *testing.T) {
	for _, c := range []struct {
		name string
		now  string
		recs []*Recording
		want string
	}{
		{"one", "12:00", []*Recording{booked("a1", "20:15", "21:45")}, "a1 20:13:00-21:55:00"},
		{"two at once", "12:00", []*Recording{booked("a1", "20:15", "21:45"), booked("b1", "20:15", "21:45")},
			"a1 20:13:00-21:55:00, b1 20:13:00-21:55:00"},
		{"three at once", "12:00", []*Recording{booked("a1", "20:15", "21:45"), booked("b1", "20:15", "21:45"), booked("c1", "20:15", "21:45")},
			"a1 20:13:00-21:55:00, b1 20:13:00-21:55:00, c1 20:15:00-21:55:00 blocked by a1 b1"},
		{"a third one right after", "12:00", []*Recording{booked("a1", "20:15", "21:45"), booked("b1", "20:15", "22:15"), booked("c1", "21:45", "23:00")},
			"a1 20:13:00-21:44:30, b1 20:13:00-22:25:00, c1 21:45:00-23:10:00"},
		{"one connection, one after the other", "12:00", []*Recording{limited(booked("a1", "20:15", "21:45")), limited(booked("a2", "21:45", "23:00"))},
			"a1 20:13:00-21:44:30, a2 21:45:00-23:10:00"},
		{"with some time between", "12:00", []*Recording{limited(booked("a1", "20:15", "21:45")), limited(booked("a2", "21:50", "23:00"))},
			"a1 20:13:00-21:49:30, a2 21:50:00-23:10:00"},
		{"only the preflight overlaps", "12:00", []*Recording{limited(booked("a1", "20:15", "21:45")), limited(booked("a2", "21:57:10", "23:00"))},
			"a1 20:13:00-21:55:00, a2 21:55:30-23:10:00"},
		{"enough time between", "12:00", []*Recording{limited(booked("a1", "20:15", "21:45")), limited(booked("a2", "22:00", "23:00"))},
			"a1 20:13:00-21:55:00, a2 21:58:00-23:10:00"},
		{"one connection, really at once", "12:00", []*Recording{limited(booked("a1", "20:15", "21:45")), limited(booked("a2", "21:44", "23:00"))},
			"a1 20:13:00-21:55:00, a2 21:44:00-23:10:00 blocked by a1"},
		{"another playlist has its own connection", "12:00", []*Recording{limited(booked("a1", "20:15", "21:45")), limited(booked("b1", "20:15", "21:45"))},
			"a1 20:13:00-21:55:00, b1 20:13:00-21:55:00"},
		{"what has no room takes none", "12:00", []*Recording{booked("a1", "20:15", "21:00"), booked("b1", "20:15", "21:00"), booked("c1", "20:15", "23:00"), booked("d1", "21:30", "23:00")},
			"a1 20:13:00-21:10:00, b1 20:13:00-21:10:00, c1 20:15:00-23:10:00 blocked by a1 b1, d1 21:28:00-23:10:00"},
		{"what runs comes first", "21:40", []*Recording{limited(booked("a1", "20:15", "22:00")), running(limited(booked("a2", "21:00", "22:30")))},
			"a1 20:15:00-22:10:00 blocked by a2, a2 20:58:00-22:40:00"},
		{"a late one takes over from padding", "21:47", []*Recording{running(limited(booked("a1", "20:15", "21:45"))), limited(booked("a2", "21:30", "23:00"))},
			"a1 20:13:00-21:47:00, a2 21:28:00-23:10:00"},
		{"what has ended stays so", "21:50", []*Recording{ending(with(limited(booked("a1", "20:15", "21:45")), func(r *Recording) { r.EffectiveEnd = at("21:44:30") })),
			with(limited(booked("a2", "21:45", "23:00")), func(r *Recording) { r.EffectiveStart = at("21:45") })},
			"a1 20:13:00-21:44:30, a2 21:45:00-23:10:00"},
		{"a stopped one is out of the way", "21:00", []*Recording{ending(limited(booked("a1", "20:15", "21:45"))),
			limited(booked("a2", "21:10", "23:00"))},
			"a1 20:13:00-21:55:00, a2 21:08:00-23:10:00"},
		{"asked for at the last minute", "20:14", []*Recording{with(booked("a1", "20:15", "21:45"), func(r *Recording) { r.AskedAt = at("20:14") })},
			"a1 20:14:00-21:55:00"},
		{"asked for too late", "20:30", []*Recording{with(booked("a1", "20:15", "21:45"), func(r *Recording) { r.AskedAt = at("20:30") })},
			"a1 20:15:00-21:55:00"},
	} {
		t.Run(c.name, func(t *testing.T) {
			for range 2 { // the result must be stable
				blocked := plan(c.recs, 2, at(c.now))
				var got []string
				for _, r := range c.recs {
					s := fmt.Sprintf("%s %s-%s", r.ID, r.EffectiveStart.Format(time.TimeOnly), r.EffectiveEnd.Format(time.TimeOnly))
					if b, ok := blocked[r.ID]; ok {
						s += " blocked by"
						for _, o := range b {
							s += " " + o.ID
						}
					}
					got = append(got, s)
				}
				if got := strings.Join(got, ", "); got != c.want {
					t.Errorf("got  %s\nwant %s", got, c.want)
				}
			}
		})
	}
}

// Whatever is booked, no more than allowed run at once, and nobody loses more
// than padding and the half minute to connect.
func FuzzPlan(f *testing.F) {
	f.Add([]byte{10, 30, 0, 40, 30, 1, 35, 20, 0, 90, 10, 1})
	f.Fuzz(func(t *testing.T, b []byte) {
		now := at("12:00")
		var recs []*Recording
		for i := 0; i+2 < len(b) && i < 36; i += 3 {
			start := now.Add(time.Duration(b[i]) * time.Minute)
			r := &Recording{ID: fmt.Sprintf("%02d", i), State: StateScheduled, Start: start.Add(time.Minute), End: start.Add(time.Duration(b[i+1]%60+2) * time.Minute),
				PaddingBefore: time.Duration(b[i+2]>>2%8) * time.Minute, PaddingAfter: time.Duration(b[i+2]>>5) * 3 * time.Minute,
				playlist: "a", AskedAt: now}
			if b[i+2]%2 == 1 { // a limit is the playlist's
				r.playlist, r.limit = "b", 1
			}
			recs = append(recs, r)
		}
		blocked := plan(recs, 2, now)
		recs = slices.DeleteFunc(recs, func(r *Recording) bool { _, ok := blocked[r.ID]; return ok })
		for _, r := range recs {
			from, to := r.wants()
			if r.EffectiveStart.Before(from) || r.EffectiveStart.After(r.Start) || r.EffectiveEnd.After(to) || r.EffectiveEnd.Before(r.End.Add(-preflight)) {
				t.Errorf("%s: %v-%v for %v-%v", r.ID, r.EffectiveStart, r.EffectiveEnd, r.Start, r.End)
			}
			at := later(r.connects(), now)
			all, same := 0, map[string]int{}
			for _, o := range recs {
				if !o.connects().After(at) && o.EffectiveEnd.After(at) {
					all++
					same[o.playlist]++
				}
			}
			if all > 2 {
				t.Errorf("%d at once at %v", all, at)
			}
			if r.limit > 0 && same[r.playlist] > r.limit {
				t.Errorf("playlist %s: %v at once at %v", r.playlist, same, at)
			}
		}
		for id, by := range blocked {
			if len(by) == 0 {
				t.Errorf("%s is blocked by nobody", id)
			}
		}
	})
}
