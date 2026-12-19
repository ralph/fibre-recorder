package scheduler

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ralph/fibre-recorder/internal/auth"
	"github.com/ralph/fibre-recorder/internal/config"
	"github.com/ralph/fibre-recorder/internal/library"
)

// stranger makes a person without a playlist. The id is the name.
func (b *bench) stranger(name string) string {
	b.Helper()
	if _, err := b.st.DB().Exec(`INSERT INTO people (id, name, created_at) VALUES (?1, ?1, '')`, name); err != nil {
		b.Fatal(err)
	}
	return name
}

// person makes a person with the bench's playlist.
func (b *bench) person(name string) string {
	b.Helper()
	b.stranger(name)
	list := listURL
	if _, created, err := b.lib.Add(b.Context(), name, library.Input{Name: &name, URL: &list}); err != nil || created {
		b.Fatalf("created: %v, %v", created, err)
	}
	return name
}

// books has somebody book something.
func (b *bench) books(by string, req Request) (*Recording, bool) {
	b.Helper()
	r, created, err := b.s.Create(b.Context(), by, req, "")
	if err != nil {
		b.Fatal(err)
	}
	synctest.Wait()
	return r, created
}

// sees returns a recording as somebody sees it, or nil.
func (b *bench) sees(by string, r *Recording) *Recording {
	b.Helper()
	got, _, err := b.s.Get(b.Context(), by, r.ID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		b.Fatal(err)
	}
	return got
}

// lists are the ids of the recordings somebody gets.
func (b *bench) lists(by string, mine bool) string {
	b.Helper()
	all, err := b.s.List(b.Context(), by, Filter{Mine: mine}, "", 100)
	if err != nil {
		b.Fatal(err)
	}
	var ids []string
	for _, r := range all {
		ids = append(ids, r.ID)
	}
	return strings.Join(ids, " ")
}

func names(r *Recording) string {
	var out []string
	for _, p := range r.People {
		out = append(out, p.Name)
	}
	return strings.Join(out, " ")
}

func TestJoin(t *testing.T) {
	onBench(t, func(b *bench) {
		ada, ben := b.person("ada"), b.person("ben")
		b.guide("one 20:15 22:00 Film", "one 20:15 22:00 Other", "one 22:00 23:00 Film", "two 20:15 22:00 Film")
		film := Request{ChannelID: b.channels["One"], Programme: &ProgrammeRef{b.at("20:15"), "Film"}}
		r, created := b.books(ada, film)
		if !created || names(r) != "ada" || !r.Mine {
			t.Fatalf("%v, %+v", created, r)
		}
		updated := r.UpdatedAt
		for _, by := range []string{ada, ben, ben} {
			if got, created := b.books(by, film); created || got.ID != r.ID || !got.Mine || !got.UpdatedAt.Equal(updated) {
				t.Errorf("%s: %v, %+v", by, created, got)
			}
		}
		if got := b.must(r); names(got) != "ada ben" || got.Mine {
			t.Errorf("the admin sees %+v", got)
		}
		// The longer padding is for both.
		longer := film
		longer.PaddingBefore, longer.PaddingAfter = new(5*time.Minute), new(time.Minute)
		if got, _ := b.books(ben, longer); got.PaddingBefore != 5*time.Minute || got.PaddingAfter != r.PaddingAfter || !got.EffectiveStart.Equal(b.at("20:10")) {
			t.Errorf("%+v", got)
		}
		longer.PaddingBefore, longer.PaddingAfter = nil, new(20*time.Minute)
		if got, _ := b.books(ben, longer); got.PaddingBefore != 5*time.Minute || !got.EffectiveEnd.Equal(b.at("22:20")) {
			t.Errorf("%+v", got)
		}

		// Others don't join: another showing, another channel, times of its own.
		for name, req := range map[string]Request{
			"later":     {ChannelID: b.channels["One"], Programme: &ProgrammeRef{b.at("22:00"), "Film"}},
			"title":     {ChannelID: b.channels["One"], Programme: &ProgrammeRef{b.at("20:15"), "Other"}},
			"two":       {ChannelID: b.channels["Two"], Programme: &ProgrammeRef{b.at("20:15"), "Film"}},
			"by time":   {ChannelID: b.channels["One"], Start: b.at("20:15"), End: b.at("22:00")},
			"no follow": {ChannelID: b.channels["One"], Programme: &ProgrammeRef{b.at("20:15"), "Film"}, FollowGuide: new(bool)},
		} {
			b.set(func(c *config.Recording) { c.MaxConcurrent = 9 })
			if got, created := b.books(ben, req); !created || names(got) != "ben" {
				t.Errorf("%s: %v, %+v", name, created, got)
			} else if _, err := b.s.Cancel(b.Context(), ben, got.ID); err != nil {
				t.Fatal(err)
			}
		}
		b.set(func(c *config.Recording) { c.MaxConcurrent = 1 })

		// The guide moves it, and it's still the same programme, also before
		// the recording has followed.
		b.guide("one 20:20 22:05 Film")
		if got, created := b.books(ben, Request{ChannelID: b.channels["One"], Programme: &ProgrammeRef{b.at("20:20"), "Film"}}); created || got.ID != r.ID {
			t.Errorf("just moved: %v, %+v", created, got)
		}
		b.goTo("20:19")
		if got, created := b.books(ben, Request{ChannelID: b.channels["One"], Programme: &ProgrammeRef{b.at("20:20"), "Film"}}); created || got.ID != r.ID {
			t.Errorf("moved: %v, %+v", created, got)
		}
		// While it's on, "record now" means the same, too.
		b.goTo("21:00")
		before := len(b.started())
		got, created := b.books(ben, Request{ChannelID: b.channels["One"], Now: true, PaddingAfter: new(30 * time.Minute)})
		if created || got.ID != r.ID || got.State != StateRecording || !got.EffectiveEnd.Equal(b.at("22:35")) || len(b.started()) != before {
			t.Errorf("now: %v, %+v", created, got)
		}
		if _, err := b.s.Cancel(b.Context(), ada, r.ID); err != nil { // they share everything
			t.Fatal(err)
		}
		if got := b.must(r); got.State != StateEnding {
			t.Fatalf("it's %s", got.State)
		}
		if got, created := b.books(ben, Request{ChannelID: b.channels["One"], Now: true}); !created || got.ID == r.ID {
			t.Errorf("the other one was stopped: %v, %+v", created, got)
		}
	})
}

// With a longer padding than there's room for, it gets what there is.
func TestJoinWithoutRoom(t *testing.T) {
	onBench(t, func(b *bench) {
		ada, ben := b.person("ada"), b.person("ben")
		b.set(func(c *config.Recording) { c.MaxConcurrent = 1 })
		b.guide("one 20:15 22:00 Film", "two 22:00 23:00 Show")
		film := Request{ChannelID: b.channels["One"], Programme: &ProgrammeRef{b.at("20:15"), "Film"}, PaddingAfter: new(time.Duration(0))}
		r, _ := b.books(ada, film)
		b.books(ada, Request{ChannelID: b.channels["Two"], Programme: &ProgrammeRef{b.at("22:00"), "Show"}})
		film.PaddingAfter = new(30 * time.Minute)
		got, created := b.books(ben, film)
		if created || got.ID != r.ID || got.PaddingAfter != 30*time.Minute || got.EffectiveEnd.After(b.at("22:00")) {
			t.Errorf("%v, %+v", created, got)
		}
	})
}

func TestSeparate(t *testing.T) {
	onBench(t, func(b *bench) {
		ada, ben := b.person("ada"), b.person("ben")
		b.guide("one 20:15 22:00 Film", "two 20:15 22:00 Show", "three 20:15 22:00 Match")
		b.set(func(c *config.Recording) { c.MaxConcurrent = 3 })
		book := func(by, channel, title string) *Recording {
			t.Helper()
			r, _ := b.books(by, Request{ChannelID: b.channels[channel], Programme: &ProgrammeRef{b.at("20:15"), title}})
			return r
		}
		film, show := book(ada, "One", "Film"), book(ben, "Two", "Show")
		both := film.ID + " " + show.ID

		// Shared, everybody has everything, and can ask for their own.
		if a, m := b.lists(ada, false), b.lists(ada, true); a != both || m != film.ID {
			t.Errorf("shared: %s, mine: %s", a, m)
		}
		if got := b.sees(ada, show); got == nil || got.Mine || names(got) != "ben" || !slices.Contains(got.Actions(), ActionEdit) {
			t.Errorf("shared: %+v", got)
		}

		b.set(func(c *config.Recording) { c.Separate = true })
		for _, c := range []struct{ by, want string }{{ada, film.ID}, {ben, show.ID}, {auth.Admin, both}} {
			if got := b.lists(c.by, false); got != c.want {
				t.Errorf("%s has %s, want %s", c.by, got, c.want)
			}
		}
		if got := b.lists(auth.Admin, true); got != "" {
			t.Errorf("the admin's own: %s", got)
		}
		_, e1 := b.s.Update(b.Context(), ada, show.ID, Change{Title: new("x")})
		_, e2 := b.s.Cancel(b.Context(), ada, show.ID)
		_, e3 := b.s.Delete(b.Context(), ada, show.ID)
		for _, err := range []error{e1, e2, e3} {
			if !errors.Is(err, ErrNotFound) {
				t.Errorf("Ben's show: %v", err)
			}
		}

		// Alone, Ada can do everything with the film; with Ben, only leave.
		if got := b.sees(ada, film); !slices.Equal(got.Actions(), []Action{ActionEdit, ActionCancel, ActionDelete}) {
			t.Errorf("actions: %v", got.Actions())
		}
		if got := book(ben, "One", "Film"); got.ID != film.ID || names(got) != "ben" {
			t.Errorf("Ben sees %+v", got)
		}
		if got := b.sees(ada, film); !slices.Equal(got.Actions(), []Action{ActionDelete}) || names(got) != "ada" {
			t.Errorf("actions: %v of %s", got.Actions(), names(got))
		}
		if got := b.must(film); names(got) != "ada ben" || !slices.Contains(got.Actions(), ActionCancel) {
			t.Errorf("the admin: %+v", got)
		}
		_, e1 = b.s.Update(b.Context(), ada, film.ID, Change{End: new(b.at("22:30"))})
		_, e2 = b.s.Cancel(b.Context(), ada, film.ID)
		for _, err := range []error{e1, e2} {
			if !errors.Is(err, ErrState) {
				t.Errorf("a film for two: %v", err)
			}
		}

		// What is in the way stays a secret, but that something is.
		var conflict *ConflictError
		b.set(func(c *config.Recording) { c.MaxConcurrent = 2 })
		if _, _, err := b.s.Create(b.Context(), ada, Request{ChannelID: b.channels["Three"], Programme: &ProgrammeRef{b.at("20:15"), "Match"}}, ""); !errors.As(err, &conflict) ||
			len(conflict.Recordings) != 1 || conflict.Recordings[0].ID != film.ID || names(conflict.Recordings[0]) != "ada" || conflict.Others != 1 {
			t.Errorf("%v, %+v", err, conflict)
		}

		// While it's running, the end can be moved, and one can leave.
		b.goTo("21:00")
		if got := b.sees(ada, film); !slices.Equal(got.Actions(), []Action{ActionExtend, ActionDelete, ActionPlay}) {
			t.Errorf("actions: %v", got.Actions())
		}
		if got, err := b.s.Update(b.Context(), ada, film.ID, Change{End: new(b.at("22:05"))}); err != nil || names(got) != "ada" {
			t.Errorf("a later end: %+v, %v", got, err)
		}
		if _, err := b.s.Cancel(b.Context(), ben, film.ID); !errors.Is(err, ErrState) {
			t.Errorf("stopping it: %v", err)
		}
		if left, err := b.s.Delete(b.Context(), ben, film.ID); left != nil || err != nil {
			t.Errorf("leaving: %+v, %v", left, err)
		}
		if b.sees(ben, film) != nil || b.sees(ada, film) == nil {
			t.Error("it's Ada's alone now")
		}
		if _, err := b.s.Delete(b.Context(), ada, film.ID); !errors.Is(err, ErrState) {
			t.Errorf("alone, it has to be stopped first: %v", err)
		}
		book(ben, "One", "Film") // after all
		b.goTo("23:00")
		if got := b.sees(ada, film); got.Status() != StatusCompleted || !got.EffectiveEnd.Equal(b.at("22:15")) {
			t.Errorf("%s until %v", got.Status(), got.EffectiveEnd)
		}

		// The last one deletes the files.
		if left, err := b.s.Delete(b.Context(), ada, film.ID); left != nil || err != nil {
			t.Fatalf("%+v, %v", left, err)
		}
		if got := b.sees(ben, film); got == nil || b.files(got) == "" {
			t.Fatal("Ben's recording is gone")
		}
		if left, err := b.s.Delete(b.Context(), ben, film.ID); left != nil || err != nil {
			t.Fatalf("%+v, %v", left, err)
		}
		if b.sees(auth.Admin, film) != nil {
			t.Error("nobody wants it, but it's there")
		}
		// The admin deletes for all, and so does everybody when it's shared.
		if _, err := b.s.Delete(b.Context(), auth.Admin, show.ID); err != nil || b.sees(ben, show) != nil {
			t.Errorf("the admin deletes: %v", err)
		}
	})
}

// What was in the way is in the history, but not whose it was.
func TestSeparateHistory(t *testing.T) {
	onBench(t, func(b *bench) {
		ada, ben := b.person("ada"), b.person("ben")
		b.set(func(c *config.Recording) { c.Separate, c.MaxConcurrent = true, 1 })
		b.guide("one 20:15 21:00 Film", "two 21:00 22:00 Show", "three 22:00 23:00 Match")
		film, _ := b.books(ben, Request{ChannelID: b.channels["One"], Programme: &ProgrammeRef{b.at("20:15"), "Film"}})
		show, _ := b.books(ada, Request{ChannelID: b.channels["Two"], Programme: &ProgrammeRef{b.at("21:00"), "Show"}})
		match, _ := b.books(ada, Request{ChannelID: b.channels["Three"], Programme: &ProgrammeRef{b.at("22:00"), "Match"}})
		b.goTo("23:30")
		details := func(by string, r *Recording) (out string) {
			_, events, err := b.s.Get(b.Context(), by, r.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range events {
				if e.Kind == EventConflict {
					out += string(e.Detail)
				}
			}
			return out
		}
		if got := details(ben, film); got == "" || strings.Contains(got, show.ID) || !strings.Contains(got, `"others":1`) {
			t.Errorf("Ben's film: %s", got)
		}
		if got := details(ada, show); !strings.Contains(got, match.ID) || strings.Contains(got, film.ID) || !strings.Contains(got, `"others":0`) {
			t.Errorf("Ada's show: %s", got)
		}
		if got := details(auth.Admin, film); !strings.Contains(got, show.ID) {
			t.Errorf("the admin: %s", got)
		}
	})
}

// Two people can have the same key, and one that brings back what its owner
// has left doesn't.
func TestKeysOfPeople(t *testing.T) {
	onBench(t, func(b *bench) {
		ada, ben := b.person("ada"), b.person("ben")
		b.guide("one 20:15 22:00 Film")
		b.set(func(c *config.Recording) { c.Separate = true })
		create := func(by string, req Request) (*Recording, bool, error) { return b.s.Create(b.Context(), by, req, "key") }
		film := Request{ChannelID: b.channels["One"], Programme: &ProgrammeRef{b.at("20:15"), "Film"}}
		first, created, err := create(ada, film)
		if err != nil || !created {
			t.Fatal(created, err)
		}
		other, created, err := create(ben, Request{ChannelID: b.channels["Two"], Start: b.at("10:00"), End: b.at("11:00")})
		if err != nil || !created || other.ID == first.ID {
			t.Errorf("Ben's key: %+v, %v, %v", other, created, err)
		}
		if _, _, err := b.s.Create(b.Context(), ben, film, "another"); err != nil {
			t.Fatal(err)
		}
		if got, created, err := create(ada, film); err != nil || created || got.ID != first.ID || !slices.Equal(got.Actions(), []Action{ActionDelete}) {
			t.Errorf("again: %+v, %v, %v", got, created, err)
		}
		if got, created, err := b.s.Create(b.Context(), ben, film, "another"); err != nil || created || got.ID != first.ID {
			t.Errorf("a booking that joined, again: %+v, %v, %v", got, created, err)
		}
		if _, err := b.s.Delete(b.Context(), ada, first.ID); err != nil {
			t.Fatal(err)
		}
		if _, _, err := create(ada, film); !errors.Is(err, ErrKeyReused) {
			t.Errorf("after leaving: %v", err)
		}
	})
}

// Somebody else's playlist can't be recorded from, and two playlists with
// the same address have one limit.
func TestPlaylistsOfPeople(t *testing.T) {
	onBench(t, func(b *bench) {
		ada := b.stranger("ada")
		name, url, limit := "Mine", "http://two.example.invalid/", 2
		b.net.bodies[url] = b.net.bodies[listURL]
		p, _, err := b.lib.Add(b.Context(), ada, library.Input{Name: &name, URL: &url, ConnectionLimit: &limit})
		if err != nil {
			t.Fatal(err)
		}
		if err := b.lib.RefreshPlaylist(b.Context(), p.ID); err != nil {
			t.Fatal(err)
		}
		cs, err := b.lib.Channels(b.Context(), ada, "", "", 10)
		if err != nil || len(cs) != 3 {
			t.Fatal(cs, err)
		}
		at := func(channel string) Request {
			return Request{ChannelID: channel, Start: b.at("10:00"), End: b.at("11:00")}
		}
		if _, _, err := b.s.Create(b.Context(), ada, at(b.channels["One"]), ""); !errors.Is(err, ErrNoChannel) {
			t.Errorf("a channel of the admin's: %v", err)
		}
		b.set(func(c *config.Recording) { c.MaxConcurrent = 9 })
		b.create(at(b.channels["One"]))
		b.books(ada, at(cs[0].ID))
		b.books(ada, at(cs[1].ID))
		if _, _, err := b.s.Create(b.Context(), ada, at(cs[2].ID), ""); !errors.As(err, new(*ConflictError)) {
			t.Errorf("a third on her own: %v", err)
		}
		// Now hers gets the address of the other one, where one is recording.
		list, one := listURL, 1
		if _, err := b.lib.Update(b.Context(), ada, p.ID, library.Input{URL: &list}); err != nil {
			t.Fatal(err)
		}
		other := at(cs[2].ID)
		other.Start, other.End = b.at("12:00"), b.at("13:00")
		b.books(ada, other)
		other.ChannelID = b.channels["Two"]
		b.create(other)
		other.ChannelID = b.channels["Three"]
		if _, _, err := b.s.Create(b.Context(), auth.Admin, other, ""); !errors.As(err, new(*ConflictError)) {
			t.Errorf("three on two connections: %v", err)
		}
		if _, err := b.lib.Update(b.Context(), auth.Admin, b.list, library.Input{ConnectionLimit: &one}); err != nil {
			t.Fatal(err)
		}
		other.Start, other.End = b.at("14:00"), b.at("15:00")
		b.create(other)
		other.ChannelID = cs[1].ID
		if _, _, err := b.s.Create(b.Context(), ada, other, ""); !errors.As(err, new(*ConflictError)) {
			t.Errorf("the lower limit counts: %v", err)
		}
		b.goTo("12:30")
		for i, c := range b.started() {
			for _, d := range b.started()[:i] {
				if d.ended.IsZero() || c.began.Before(d.ended) {
					t.Errorf("two connections at once: %s began at %v, %s ended at %v", c.job.Dir, c.began, d.job.Dir, d.ended)
				}
			}
		}
	})
}
