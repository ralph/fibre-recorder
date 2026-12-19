package scheduler

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ralph/fibre-recorder/internal/auth"
	"github.com/ralph/fibre-recorder/internal/config"
	"github.com/ralph/fibre-recorder/internal/store"
)

func TestCreateRefuses(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 20:15 21:45 Film", "one 08:00 09:00 Old")
		b.skipTo("12:00")
		one, start, end := b.channels["One"], b.at("13:00"), b.at("14:00")
		film := &ProgrammeRef{b.at("20:15"), "Film"}
		for name, c := range map[string]struct {
			req  Request
			want error
		}{
			"no channel":                {Request{ChannelID: "nope", Start: start, End: end}, ErrNoChannel},
			"nothing to record":         {Request{ChannelID: one}, ErrInvalid},
			"now and a start":           {Request{ChannelID: one, Now: true, Start: start, End: end}, ErrInvalid},
			"a programme and now":       {Request{ChannelID: one, Now: true, Programme: film}, ErrInvalid},
			"a programme with an end":   {Request{ChannelID: one, Programme: film, End: end}, ErrInvalid},
			"no such programme":         {Request{ChannelID: one, Programme: &ProgrammeRef{b.at("20:15"), "Movie"}}, ErrNoProgramme},
			"no such time":              {Request{ChannelID: one, Programme: &ProgrammeRef{b.at("20:16"), "Film"}}, ErrNoProgramme},
			"a programme that's over":   {Request{ChannelID: one, Programme: &ProgrammeRef{b.at("08:00"), "Old"}}, ErrInvalid},
			"a duration without now":    {Request{ChannelID: one, Start: start, End: end, Duration: time.Hour}, ErrInvalid},
			"a short duration":          {Request{ChannelID: one, Now: true, Duration: 59 * time.Second}, ErrInvalid},
			"a duration and an end":     {Request{ChannelID: one, Now: true, Duration: time.Hour, End: end}, ErrInvalid},
			"padding before now":        {Request{ChannelID: one, Now: true, PaddingBefore: new(time.Minute)}, ErrInvalid},
			"a start without an end":    {Request{ChannelID: one, Start: start}, ErrInvalid},
			"an end before the start":   {Request{ChannelID: one, Start: end, End: start}, ErrInvalid},
			"in the past":               {Request{ChannelID: one, Start: b.at("10:00"), End: b.at("11:00")}, ErrInvalid},
			"too long":                  {Request{ChannelID: one, Start: start, End: start.Add(12*time.Hour + time.Second)}, ErrInvalid},
			"too short":                 {Request{ChannelID: one, Start: start, End: start.Add(59 * time.Second)}, ErrInvalid},
			"negative padding":          {Request{ChannelID: one, Start: start, End: end, PaddingBefore: new(-time.Second)}, ErrInvalid},
			"a lot of padding":          {Request{ChannelID: one, Start: start, End: end, PaddingAfter: new(MaxPadding + time.Second)}, ErrInvalid},
			"a long title":              {Request{ChannelID: one, Start: start, End: end, Title: strings.Repeat("ü", MaxTitle+1)}, ErrInvalid},
			"a title with a line break": {Request{ChannelID: one, Start: start, End: end, Title: "a\nb"}, ErrInvalid},
			"following nothing":         {Request{ChannelID: one, Start: start, End: end, FollowGuide: new(true)}, ErrInvalid},
			"following with an end":     {Request{ChannelID: one, Now: true, End: end, FollowGuide: new(true)}, ErrInvalid},
			"far away":                  {Request{ChannelID: one, Start: start.AddDate(8000, 0, 0), End: end.AddDate(8000, 0, 0)}, ErrInvalid},
		} {
			if _, _, err := b.s.Create(b.Context(), auth.Admin, c.req, "key"); !errors.Is(err, c.want) {
				b.Errorf("%s: %v", name, err)
			}
		}
		if all, err := b.s.List(b.Context(), auth.Admin, Filter{}, "", 10); err != nil || len(all) != 0 {
			b.Errorf("%d recordings, %v", len(all), err)
		}
		// The playlist doesn't have it any more.
		if _, err := b.st.DB().Exec(`UPDATE channels SET gone_at = ? WHERE id = ?`, store.Time(time.Now()), one); err != nil {
			b.Fatal(err)
		}
		if _, _, err := b.s.Create(b.Context(), auth.Admin, Request{ChannelID: one, Start: start, End: end}, ""); !errors.Is(err, ErrInvalid) {
			b.Errorf("a channel that's gone: %v", err)
		}
	})
}

func TestTooManyScheduled(t *testing.T) {
	onBench(t, func(b *bench) {
		r := b.create(Request{ChannelID: b.channels["One"], Start: b.at("10:00"), End: b.at("11:00")})
		b.stop()
		if _, err := b.st.DB().Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
			INSERT INTO recordings (id, origin, title, channel_name, follow_guide, start_at, end_at, padding_before, padding_after, asked_at, effective_start, effective_end, state, status, created_at, updated_at)
			SELECT id || i, origin, title, channel_name, 0, start_at, end_at, 0, 0, asked_at, effective_start, effective_end, state, status, created_at, updated_at FROM recordings, n WHERE id = ?`,
			MaxScheduled-1, r.ID); err != nil {
			b.Fatal(err)
		}
		req := Request{ChannelID: b.channels["One"], Start: b.at("12:00"), End: b.at("13:00")}
		if _, _, err := b.s.Create(b.Context(), auth.Admin, req, ""); !errors.Is(err, ErrTooMany) {
			b.Error(err)
		}
		if _, err := b.s.Cancel(b.Context(), auth.Admin, r.ID); err != nil {
			b.Fatal(err)
		}
		// The others are in each other's way, but that isn't its fault.
		if _, _, err := b.s.Create(b.Context(), auth.Admin, req, ""); err != nil {
			b.Error(err)
		}
	})
}

func TestIdempotency(t *testing.T) {
	onBench(t, func(b *bench) {
		req := Request{ChannelID: b.channels["One"], Now: true, Duration: time.Hour}
		first, created, err := b.s.Create(b.Context(), auth.Admin, req, "a")
		if err != nil || !created {
			b.Fatal(err)
		}
		b.goTo("00:10")
		again, created, err := b.s.Create(b.Context(), auth.Admin, req, "a")
		if err != nil || created || again.ID != first.ID || again.State != StateRecording {
			b.Errorf("%+v, %v, %v", again, created, err)
		}
		other := req
		other.Duration = 2 * time.Hour
		if _, _, err := b.s.Create(b.Context(), auth.Admin, other, "a"); !errors.Is(err, ErrKeyReused) {
			b.Error(err)
		}
		if _, _, err := b.s.Create(b.Context(), auth.Admin, req, strings.Repeat("a", MaxKey+1)); !errors.Is(err, ErrInvalid) {
			b.Error(err)
		}
		// The same moment in another time zone is the same.
		at := Request{ChannelID: b.channels["Two"], Start: b.at("10:00"), End: b.at("11:00")}
		if _, _, err := b.s.Create(b.Context(), auth.Admin, at, "z"); err != nil {
			b.Fatal(err)
		}
		zone := time.FixedZone("", 3600)
		at.Start, at.End = at.Start.In(zone), at.End.In(zone)
		if _, created, err := b.s.Create(b.Context(), auth.Admin, at, "z"); err != nil || created {
			b.Error(created, err)
		}
		// A booking that was refused can be sent again.
		b.set(func(c *config.Recording) { c.MaxConcurrent = 1 })
		var conflict *ConflictError
		if _, _, err := b.s.Create(b.Context(), auth.Admin, req, "b"); !errors.As(err, &conflict) {
			b.Error(err)
		}
		if _, err := b.s.Cancel(b.Context(), auth.Admin, first.ID); err != nil {
			b.Fatal(err)
		}
		b.goTo("00:11")
		second, created, err := b.s.Create(b.Context(), auth.Admin, req, "b")
		if err != nil || !created {
			b.Error(created, err)
		}
		// The key of a deleted recording doesn't book it again.
		if err := b.delete(first.ID); err != nil {
			b.Fatal(err)
		}
		if _, _, err := b.s.Create(b.Context(), auth.Admin, req, "a"); !errors.Is(err, ErrKeyReused) {
			b.Error(err)
		}
		if _, err := b.s.Cancel(b.Context(), auth.Admin, second.ID); err != nil {
			b.Fatal(err)
		}
		b.goTo("00:12")
		time.Sleep(24 * time.Hour)
		if _, created, err := b.s.Create(b.Context(), auth.Admin, req, "a"); err != nil || !created {
			b.Errorf("a day later: %v, %v", created, err)
		}
	})
}

// The answer to a booking has the same times as every later one.
func TestBookedTimes(t *testing.T) {
	onBench(t, func(b *bench) {
		time.Sleep(1234567 * time.Nanosecond)
		r := b.create(Request{ChannelID: b.channels["One"], Start: b.at("10:00"), End: b.at("11:00")})
		got, _ := b.get(r)
		for _, at := range [][2]time.Time{{r.CreatedAt, got.CreatedAt}, {r.UpdatedAt, got.UpdatedAt}} {
			if at[0].Format(time.RFC3339Nano) != at[1].Format(time.RFC3339Nano) {
				b.Errorf("booked at %s, read %s", at[0], at[1])
			}
		}
	})
}

// A booking for something that's on already records the rest.
func TestLateBooking(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 20:15 20:45 Film")
		b.skipTo("20:20")
		r := b.book("One 20:15 Film")
		b.window(r, "20:15:00-20:55:00")
		b.expect(r, "recording", "scheduled late_start started")
		b.goTo("21:00")
		b.expect(r, "partial late_start", "scheduled late_start started finished")
	})
}

func TestUpdate(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 20:15 21:45 Film", "two 20:15 21:45 Show", "three 22:00 23:00 News")
		film, _, news := b.book("One 20:15 Film"), b.book("Two 20:15 Show"), b.book("Three 22:00 News")
		update := func(r *Recording, c Change) error {
			b.Helper()
			_, err := b.s.Update(b.Context(), auth.Admin, r.ID, c)
			synctest.Wait()
			return err
		}
		if err := update(film, Change{Title: new(" Movie "), PaddingAfter: new(time.Minute)}); err != nil {
			b.Fatal(err)
		}
		b.window(film, "20:13:00-21:46:00")
		if got := b.expect(film, "scheduled", "scheduled changed"); got.Title != "Movie" || !got.FollowGuide {
			b.Errorf("%+v", got)
		}
		if err := update(film, Change{Title: new("Movie"), End: new(b.at("21:45"))}); err != nil {
			b.Fatal(err)
		}
		b.expect(film, "scheduled", "scheduled changed") // as it was
		var conflict *ConflictError
		if err := update(news, Change{Start: new(b.at("21:00"))}); !errors.As(err, &conflict) || len(conflict.Recordings) != 2 {
			b.Errorf("%v", err)
		}
		if err := update(news, Change{End: new(b.at("21:00"))}); !errors.Is(err, ErrInvalid) {
			b.Errorf("%v", err)
		}
		if err := update(news, Change{Start: new(b.at("22:30"))}); err != nil {
			b.Fatal(err)
		}
		if got := b.expect(news, "scheduled", "scheduled changed"); got.FollowGuide || !got.End.Equal(b.at("23:00")) {
			b.Errorf("%+v", got)
		}

		b.skipTo("20:00")
		b.goTo("21:00")
		for name, c := range map[string]Change{"title": {Title: new("x")}, "start": {Start: new(b.at("20:00"))}, "padding": {PaddingAfter: new(time.Hour)}, "earlier end": {End: new(b.at("21:30"))}} {
			if err := update(film, c); !errors.Is(err, ErrState) {
				b.Errorf("%s: %v", name, err)
			}
		}
		if err := update(film, Change{End: new(b.at("21:55"))}); err != nil {
			b.Fatal(err)
		}
		b.goTo("21:55:30")
		b.expect(film, "recording", "scheduled changed started changed")
		b.goTo("21:57")
		b.expect(film, "completed", "scheduled changed started changed finished")
		if err := update(film, Change{Title: new("x")}); !errors.Is(err, ErrState) {
			b.Error(err)
		}
		if err := update(&Recording{ID: "nope"}, Change{}); !errors.Is(err, ErrNotFound) {
			b.Error(err)
		}
	})
}

// A recording that's on can be made longer at the cost of another one's
// padding, but not of another one.
func TestLongerAgainstOthers(t *testing.T) {
	onBench(t, func(b *bench) {
		b.set(func(c *config.Recording) { c.MaxConcurrent = 1 })
		one := b.create(Request{ChannelID: b.channels["One"], Now: true, Duration: 10 * time.Minute})
		two := b.create(Request{ChannelID: b.channels["Two"], Start: b.at("00:20"), End: b.at("00:30")})
		b.window(two, "00:18:00-00:40:00")
		if _, err := b.s.Update(b.Context(), auth.Admin, one.ID, Change{End: new(b.at("00:20"))}); err != nil {
			b.Fatal(err)
		}
		synctest.Wait()
		b.window(one, "00:00:00-00:19:30")
		b.window(two, "00:20:00-00:40:00")
		var conflict *ConflictError
		if _, err := b.s.Update(b.Context(), auth.Admin, one.ID, Change{End: new(b.at("00:21"))}); !errors.As(err, &conflict) || len(conflict.Recordings) != 1 || conflict.Recordings[0].ID != two.ID {
			b.Errorf("%v", err)
		}
		b.goTo("00:45")
		b.expect(one, "completed", "scheduled started changed conflict finished")
		b.expect(two, "completed", "scheduled conflict started finished")
	})
}

func TestDelete(t *testing.T) {
	onBench(t, func(b *bench) {
		r := b.create(Request{ChannelID: b.channels["One"], Start: b.at("01:00"), End: b.at("02:00")})
		if err := b.delete(r.ID); err != nil {
			b.Fatal(err)
		}
		if err := b.delete(r.ID); !errors.Is(err, ErrNotFound) {
			b.Error(err)
		}
		b.goTo("01:30")
		if len(b.started()) != 0 {
			b.Error("it was recorded anyway")
		}

		// Only a folder of its own is deleted.
		r = b.create(Request{ChannelID: b.channels["One"], Now: true, Duration: time.Minute})
		b.goTo("01:35")
		keep := filepath.Join(b.cfg.Paths.Recordings, "keep")
		if err := os.WriteFile(keep, nil, 0o644); err != nil {
			b.Fatal(err)
		}
		dir := b.must(r).Dir
		for _, bad := range []string{".", "..", "../x", "/", "2000/..", "2000", "cache/session", "2026/somebody else's", "cache/" + filepath.Base(dir), filepath.Base(dir)} {
			if _, err := b.st.DB().Exec(`UPDATE recordings SET dir = ? WHERE id = ?`, bad, r.ID); err != nil {
				b.Fatal(err)
			}
			if err := b.delete(r.ID); err == nil {
				b.Errorf("%q was deleted", bad)
			}
		}
		if _, err := os.Stat(keep); err != nil {
			b.Error(err)
		}
		if _, err := b.st.DB().Exec(`UPDATE recordings SET dir = ? WHERE id = ?`, dir, r.ID); err != nil {
			b.Fatal(err)
		}
		if err := b.delete(r.ID); err != nil {
			b.Error(err)
		}
	})
}

func TestList(t *testing.T) {
	onBench(t, func(b *bench) {
		var ids []string
		for i := range 4 {
			r := b.create(Request{ChannelID: b.channels[[]string{"One", "Two"}[i%2]], Start: b.at(fmt.Sprintf("%02d:00", 23-i)), End: b.at(fmt.Sprintf("%02d:30", 23-i))})
			ids = append(ids, r.ID)
			time.Sleep(time.Second)
		}
		if _, err := b.s.Cancel(b.Context(), auth.Admin, ids[0]); err != nil {
			b.Fatal(err)
		}
		for _, c := range []struct {
			f     Filter
			after int
			limit int
			want  []int
		}{
			{Filter{}, -1, 10, []int{0, 1, 2, 3}},
			{Filter{}, 0, 2, []int{1, 2}},
			{Filter{Channel: b.channels["One"]}, -1, 10, []int{0, 2}},
			{Filter{Statuses: []Status{StatusCancelled}}, -1, 10, []int{0}},
			{Filter{Statuses: []Status{StatusCancelled, StatusScheduled}, Channel: b.channels["One"]}, -1, 10, []int{0, 2}},
		} {
			after := ""
			if c.after >= 0 {
				after = ids[c.after]
			}
			got, err := b.s.List(b.Context(), auth.Admin, c.f, after, c.limit)
			if err != nil {
				b.Fatal(err)
			}
			var have, want []string
			for _, r := range got {
				have = append(have, r.ID)
			}
			for _, i := range c.want {
				want = append(want, ids[i])
			}
			if strings.Join(have, " ") != strings.Join(want, " ") {
				b.Errorf("%+v: %v, want %v", c, have, want)
			}
		}
	})
}

// A guide can have anything, and all of it can be recorded.
func TestOddProgrammes(t *testing.T) {
	onBench(t, func(b *bench) {
		long := strings.TrimSpace(strings.Repeat("Long ", 60))
		b.guide("one 00:00 14:00 Shop", "two 20:00 21:00 "+long)
		if r := b.create(Request{ChannelID: b.channels["One"], Now: true}); !r.End.Equal(b.at("12:00")) || !r.FollowGuide {
			b.Errorf("%+v", r)
		}
		if r := b.book("Two 20:00 " + long); len([]rune(r.Title)) > MaxTitle || !strings.HasSuffix(r.Title, "Long…") {
			b.Errorf("title %q", r.Title)
		}
	})
	if got := tidy(" a\n\tb\x00\xff "); got != "a b" {
		t.Errorf("%q", got)
	}
}
