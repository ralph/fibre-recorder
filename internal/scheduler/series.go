package scheduler

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/ralph/fibre-recorder/internal/auth"
	"github.com/ralph/fibre-recorder/internal/episode"
	"github.com/ralph/fibre-recorder/internal/library"
	"github.com/ralph/fibre-recorder/internal/series"
	"github.com/ralph/fibre-recorder/internal/store"
)

// Series rules (decision 58): the scheduler books what they want, like a
// person would, but what people book comes first.

const (
	// seriesLimit is how many scheduled recordings there can be for a series
	// to book another: the rest is for people.
	seriesLimit = MaxScheduled - 200
	// keepShowings is how long it's remembered what the guide had.
	keepShowings = 30 * 24 * time.Hour
	// guideReach is further ahead than any guide is kept.
	guideReach = 60 * 24 * time.Hour
)

// Series is a rule, and whose it is.
type Series struct {
	ID, Title, ChannelID, ChannelName string
	Rule                              series.Rule
	PaddingBefore, PaddingAfter       *time.Duration // nil: the recorder's
	People                            []auth.Person
	Mine                              bool
	source                            string // as in Recording
	limit                             int
	shared                            bool      // others want it whom somebody doesn't see
	Scheduled                         int       // recordings that haven't begun
	NextStart                         time.Time // of them, without padding; or zero
	CreatedAt, UpdatedAt              time.Time
}

// seriesEpisode is what became of a showing.
type seriesEpisode struct {
	id        int64
	recording string          // empty if it's deleted, or there was none
	programme storedProgramme // only if it may still be ahead, or has to be read again
	showing   series.Showing  // where and how the guide has it
	state     series.State
	changed   bool // since it was stored
}

const selectSeries = `SELECT s.id, s.title, s.show, s.family, s.channel_id, c.name, ` + sourceColumns + `, s.at_minute, s.days, s.zone, s.evening_minute, s.repeats,
	s.padding_before, s.padding_after, s.created_at, s.updated_at,
	(SELECT json_group_array(json_object('id', id, 'name', name)) FROM
		(SELECT p.id, p.name FROM series_people w JOIN people p ON p.id = w.person_id WHERE w.series_id = s.id ORDER BY p.id)),
	(SELECT count(*) FROM recordings WHERE state = 'scheduled' AND id IN (SELECT recording_id FROM series_episodes WHERE series_id = s.id AND state = 'planned')),
	(SELECT min(start_at) FROM recordings WHERE state = 'scheduled' AND id IN (SELECT recording_id FROM series_episodes WHERE series_id = s.id AND state = 'planned'))
	FROM series s JOIN channels c ON c.id = s.channel_id `

func scanSeries(row store.Scanner) (*Series, error) {
	r := &Series{}
	var at, evening, before, after sql.NullInt64
	var days int
	var zone string
	err := row.Scan(&r.ID, &r.Title, &r.Rule.Show, &r.Rule.Family, &r.ChannelID, &r.ChannelName, &r.source, &r.limit, &at, &days, &zone, &evening, &r.Rule.Repeats,
		&before, &after, moment{&r.CreatedAt}, moment{&r.UpdatedAt}, parsed{&r.People}, &r.Scheduled, moment{&r.NextStart})
	if err != nil {
		return nil, err
	}
	if r.Rule.Zone, err = time.LoadLocation(zone); err != nil {
		return nil, err
	}
	clock := func(n sql.NullInt64) *series.Clock {
		if !n.Valid {
			return nil
		}
		c := series.Clock(n.Int64)
		return &c
	}
	seconds := func(n sql.NullInt64) *time.Duration {
		if !n.Valid {
			return nil
		}
		d := time.Duration(n.Int64) * time.Second
		return &d
	}
	r.Rule.At, r.Rule.Evening = clock(at), clock(evening)
	r.PaddingBefore, r.PaddingAfter = seconds(before), seconds(after)
	for d := time.Sunday; d <= time.Saturday; d++ {
		if days&(1<<d) != 0 {
			r.Rule.Days = append(r.Rule.Days, d)
		}
	}
	return r, nil
}

func findSeries(ctx context.Context, q querier, where string, args ...any) ([]*Series, error) {
	rows, err := q.QueryContext(ctx, selectSeries+where, args...)
	return store.Collect(rows, err, scanSeries)
}

func findEpisodes(ctx context.Context, q querier, r *Series, now time.Time) ([]*seriesEpisode, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, coalesce(recording_id, ''), CASE WHEN version <> ?1 OR state IN ('planned', 'skipped') AND guide_start > ?2 THEN programme END,
		guide_start, title, episode, version, state FROM series_episodes WHERE series_id = ?3 ORDER BY guide_start, id`, episode.Version, store.Time(now.Add(-24*time.Hour)), r.ID)
	return store.Collect(rows, err, func(row store.Scanner) (*seriesEpisode, error) {
		e := &seriesEpisode{}
		var version int
		err := row.Scan(&e.id, &e.recording, parsed{&e.programme}, moment{&e.showing.Start}, &e.showing.Title, parsed{&e.showing.ID}, &version, &e.state)
		if err == nil && version != episode.Version {
			e.showing.ID, e.changed = r.showing(listed(e.programme.entry(r.ChannelID))).ID, true
		}
		return e, err
	})
}

// entry is a stored programme as the guide had it.
func (p storedProgramme) entry(channelID string) library.Programme {
	return library.Programme{ChannelID: channelID, Title: p.Title, Subtitle: p.Subtitle, Description: p.Description, Episode: p.Episode, Start: p.Start, End: p.End}
}

// trySeries is runSeries, but what goes wrong there costs no recording: then
// it's tried again at the next pass.
func (s *Scheduler) trySeries(ctx context.Context, tx *sql.Tx, open []*Recording, now time.Time) ([]*Recording, error) {
	// What the recordings have followed is kept either way.
	if err := s.saveAll(ctx, tx, open, now); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `SAVEPOINT series`); err != nil {
		return nil, err
	}
	after, err := s.runSeries(ctx, tx, open, now)
	if err == nil {
		_, err := tx.ExecContext(ctx, `RELEASE series`)
		return after, err
	}
	if ctx.Err() != nil {
		return nil, err
	}
	s.Log.Error("the series can't be looked after", "err", err)
	s.series.Store(true)
	if _, err := tx.ExecContext(ctx, `ROLLBACK TO series; RELEASE series`); err != nil {
		return nil, err
	}
	return findOpen(ctx, tx, now)
}

// channelNames are the names that the rules' channels have now, by rule. Rules
// whose channel got another one are told to the event channel: the library
// renames channels, and doesn't know who shows them.
func (s *Scheduler) channelNames(ctx context.Context, tx *sql.Tx) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT s.id, c.name FROM series s JOIN channels c ON c.id = s.channel_id`)
	all, err := store.Collect(rows, err, func(row store.Scanner) (n [2]string, err error) { err = row.Scan(&n[0], &n[1]); return n, err })
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, n := range all {
		id, name := n[0], n[1]
		names[id] = name
		if was, ok := s.names[id]; ok && was != name {
			if err := touchSeries(ctx, tx, id); err != nil {
				return nil, err
			}
		}
	}
	return names, nil
}

// runSeries books what the rules want, the oldest rule first, and calls off
// what is gone. open is every recording with something left to do; it returns
// them with the new ones.
func (s *Scheduler) runSeries(ctx context.Context, tx *sql.Tx, open []*Recording, now time.Time) ([]*Recording, error) {
	rules, err := findSeries(ctx, tx, `ORDER BY s.id`)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM series_showings WHERE start < ?`, store.Time(now.Add(-keepShowings))); err != nil {
		return nil, err
	}
	// They are read while nobody can write: with one from before, a booking
	// that has just moved could look as if its programme was gone.
	guides := map[string]*channelGuide{} // rules share channels
	for _, r := range rules {
		guide, ok := guides[r.ChannelID]
		if !ok {
			guide = s.guideOf(ctx, r.ChannelID, now)
			guides[r.ChannelID] = guide
		}
		if open, err = s.runRule(ctx, tx, r, guide, open, occasion{}, now); err != nil {
			return nil, err
		}
	}
	return open, nil
}

// channelGuide is what a channel has from a day ago on, by start.
type channelGuide struct {
	programmes []library.Programme
	listed     []listedProgramme // the same, read
	whole      bool              // all of it could be read
}

// listedProgramme is a programme with what rules need to know of it.
type listedProgramme struct {
	library.Programme
	episode.Reading
	family, member string // if the title is like a family's
}

func listed(p library.Programme) listedProgramme {
	l := listedProgramme{Programme: p, Reading: readProgramme(p)}
	l.family, l.member, _ = episode.Family(p.Title)
	return l
}

// guideOf reads a channel's guide. If a part of it is broken, it's the rest,
// and a later guide brings the rules another run.
func (s *Scheduler) guideOf(ctx context.Context, channelID string, now time.Time) *channelGuide {
	all, err := s.Library.Listing(ctx, channelID, now.Add(-24*time.Hour), now.Add(guideReach))
	if err != nil {
		s.Log.Error("the guide can't be read as a whole for series", "channel", channelID, "err", err)
	}
	g := &channelGuide{all, make([]listedProgramme, len(all)), err == nil}
	for i, p := range all {
		g.listed[i] = listed(p)
	}
	return g
}

// occasion is why a rule is run, if it isn't only because something else has
// changed.
type occasion struct {
	first   *ProgrammeRef // the programme it has just been made from, which may be on already
	changed bool          // it may not want any more what it has booked
}

// outlook is a rule and the guide, before anything is decided.
type outlook struct {
	ahead    []series.Showing
	seen     []series.Showing        // also those that the guide has dropped since
	before   map[slot]series.Showing // those that were noted already
	wrong    []series.Showing        // of them, those that the guide has corrected since
	episodes []*seriesEpisode
	past     []series.Past // of the episodes
	gone     []*seriesEpisode
}

// slot is what identifies a programme of a channel.
type slot struct {
	start int64
	title string
}

func slotOf(start time.Time, title string) slot { return slot{start.UnixNano(), title} }

// showing is a programme as the rule's show has it.
func (r *Series) showing(p listedProgramme) series.Showing {
	id := p.ID
	if r.Rule.Family && id.Name == "" {
		id.Name = p.member
	}
	return series.Showing{Title: p.Title, Start: p.Start, End: p.End, Repeat: p.Repeat, ID: id}
}

// look reads what there is to decide on for a rule. It writes nothing.
func (s *Scheduler) look(ctx context.Context, q querier, r *Series, guide *channelGuide, open []*Recording, why occasion, now time.Time) (*outlook, error) {
	o := &outlook{}
	var err error
	if o.before, err = seenBefore(ctx, q, r.ID, now); err != nil {
		return nil, err
	}
	dropped := maps.Clone(o.before)
	for _, p := range guide.listed {
		if !r.Rule.Takes(p.Show, p.family) {
			continue
		}
		showing := r.showing(p)
		delete(dropped, slotOf(p.Start, p.Title))
		o.seen = append(o.seen, showing)
		if p.Start.After(now) || why.first != nil && p.End.After(now) && p.Start.Equal(why.first.Start) && p.Title == why.first.Title {
			o.ahead = append(o.ahead, showing)
		}
	}
	for _, p := range dropped {
		// If the guide has something else at that time now, it wasn't there.
		// Kept, it would be a second showing that touches the corrected one.
		if occupied(guide.programmes, p.Start, p.End) {
			o.wrong = append(o.wrong, p)
		} else {
			o.seen = append(o.seen, p)
		}
	}
	slices.SortFunc(o.seen, func(a, b series.Showing) int { return cmp.Or(a.Start.Compare(b.Start), cmp.Compare(a.Title, b.Title)) })
	if o.episodes, err = findEpisodes(ctx, q, r, now); err != nil {
		return nil, err
	}
	for _, e := range o.episodes {
		rec := recordingOf(open, e.recording)
		mine := e.state == series.Planned && rec != nil && rec.planned() && !rec.ByHand
		if p := e.programme.Programme; p != nil && (e.state == series.Planned || e.state == series.Skipped) {
			start, end := e.showing.Start, e.showing.Start.Add(p.End.Sub(p.Start))
			if rec == nil {
				rec = &Recording{ChannelID: r.ChannelID, Programme: p, Told: e.programme.Told, FollowGuide: true, GuideStart: start, Start: start, End: end, State: StateScheduled}
			}
			if end.After(now) {
				best, ambiguous := rec.in(between(guide.programmes, p.Start.Add(-moveMax), p.Start.Add(moveMax)))
				if best == nil && !ambiguous && mine && occupied(guide.programmes, rec.Start, rec.End) {
					o.gone = append(o.gone, e)
					continue
				}
				if best != nil && !ambiguous {
					is := r.showing(listed(*best))
					e.changed = e.changed || !is.Start.Equal(e.showing.Start) || is.Title != e.showing.Title || is.ID != e.showing.ID
					e.showing = is
				}
			}
		}
		o.past = append(o.past, series.Past{Showing: e.showing, State: e.state, Ref: e.recording, Open: why.changed && mine})
	}
	return o, nil
}

// planned is the recording of a showing, or empty.
func (o *outlook) planned(start time.Time, title string) string {
	for _, p := range o.past {
		if p.State == series.Planned && p.Start.Equal(start) && p.Title == title {
			return p.Ref
		}
	}
	return ""
}

// between is what starts in a part of a guide, which is by start.
func between(guide []library.Programme, from, to time.Time) []library.Programme {
	at := func(p library.Programme, t time.Time) int { return p.Start.Compare(t) }
	i, _ := slices.BinarySearchFunc(guide, from, at)
	j, _ := slices.BinarySearchFunc(guide, to.Add(1), at)
	return guide[i:j]
}

func recordingOf(open []*Recording, id string) *Recording {
	if i := slices.IndexFunc(open, func(r *Recording) bool { return r.ID == id }); i >= 0 {
		return open[i]
	}
	return nil
}

// occupied says whether the guide has something between two times. If not, it
// may just be incomplete.
func occupied(guide []library.Programme, from, to time.Time) bool {
	return slices.ContainsFunc(guide, func(p library.Programme) bool { return p.Start.Before(to) && p.End.After(from) })
}

// seenBefore is what the guide has had of a rule's show until now.
func seenBefore(ctx context.Context, q querier, id string, now time.Time) (map[slot]series.Showing, error) {
	rows, err := q.QueryContext(ctx, `SELECT start, end, title, episode FROM series_showings WHERE series_id = ? AND version = ? AND start >= ? AND start <= ?`,
		id, episode.Version, store.Time(now.Add(-keepShowings)), store.Time(now))
	all, err := store.Collect(rows, err, func(row store.Scanner) (p series.Showing, err error) {
		err = row.Scan(moment{&p.Start}, moment{&p.End}, &p.Title, parsed{&p.ID})
		return p, err
	})
	out := map[slot]series.Showing{}
	for _, p := range all {
		out[slotOf(p.Start, p.Title)] = p
	}
	return out, err
}

// save writes down what the guide has of a rule's show once it's on, as the
// guide itself forgets it after a day, and where it has the episodes now.
func (o *outlook) save(ctx context.Context, tx *sql.Tx, id string, now time.Time) error {
	for _, p := range o.seen {
		if was, ok := o.before[slotOf(p.Start, p.Title)]; p.Start.After(now) || ok && was.End.Equal(p.End) && was.ID == p.ID {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO series_showings (series_id, start, end, title, episode, version) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT DO UPDATE SET end = excluded.end, episode = excluded.episode, version = excluded.version`,
			id, store.Time(p.Start), store.Time(p.End), p.Title, document(p.ID), episode.Version); err != nil {
			return err
		}
	}
	for _, p := range o.wrong {
		if _, err := tx.ExecContext(ctx, `DELETE FROM series_showings WHERE series_id = ? AND start = ? AND title = ?`, id, store.Time(p.Start), p.Title); err != nil {
			return err
		}
	}
	for _, e := range o.episodes {
		if !e.changed {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE series_episodes SET guide_start = ?, title = ?, episode = ?, version = ? WHERE id = ?`,
			store.Time(e.showing.Start), e.showing.Title, document(e.showing.ID), episode.Version, e.id); err != nil {
			return err
		}
	}
	return nil
}

// runRule books what one rule wants.
func (s *Scheduler) runRule(ctx context.Context, tx *sql.Tx, r *Series, guide *channelGuide, open []*Recording, why occasion, now time.Time) ([]*Recording, error) {
	if len(guide.programmes) == 0 || !guide.whole {
		if !why.changed {
			return open, nil // everything stays
		}
		guide = &channelGuide{} // but what is at another time than the rule's now
	}
	o, err := s.look(ctx, tx, r, guide, open, why, now)
	if err != nil {
		return nil, err
	}
	if err := o.save(ctx, tx, r.ID, now); err != nil {
		return nil, err
	}
	for _, e := range o.gone {
		if err := s.withdraw(ctx, tx, recordingOf(open, e.recording), now, ""); err != nil {
			return nil, err
		}
	}
	var failed error
	decisions := r.Rule.Decide(o.ahead, o.seen, o.past, func(p series.Showing) bool {
		if failed != nil {
			return false
		}
		var rec *Recording
		if !s.mayFit(open, r, p, now) {
			return false
		}
		if rec, failed = s.bookFor(ctx, tx, r, open, ProgrammeRef{p.Start, p.Title}, now); rec == nil {
			return false
		}
		if recordingOf(open, rec.ID) == nil {
			open = append(open, rec)
		}
		return true
	})
	if failed != nil {
		return nil, failed
	}
	// The guide may not have what is booked just now.
	for _, p := range o.past {
		if p.Open && !r.Rule.InTime(p.Start) && !slices.ContainsFunc(decisions, func(d series.Decision) bool { return d.Ref == p.Ref }) {
			decisions = append(decisions, series.Decision{Showing: p.Showing, Reason: series.OtherTime, Ref: p.Ref})
		}
	}
	wanted := map[string]bool{} // the guide may have one twice, with two titles
	for _, d := range decisions {
		wanted[d.Ref] = wanted[d.Ref] || d.Reason == series.Record
	}
	for _, d := range decisions {
		if d.Ref == "" || wanted[d.Ref] {
			continue
		}
		if err := touchBooking(ctx, tx, d.Ref); err != nil { // it may stay, for others
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM series_episodes WHERE series_id = ? AND recording_id = ? AND state = 'planned'`, r.ID, d.Ref); err != nil {
			return nil, err
		}
		if err := s.release(ctx, tx, recordingOf(open, d.Ref), now); err != nil {
			return nil, err
		}
	}
	return open, nil
}

// mayFit says whether it's worth trying to book a showing, without asking the
// database: that is most of the work when many have no room.
func (s *Scheduler) mayFit(open []*Recording, r *Series, p series.Showing, now time.Time) bool {
	if slices.ContainsFunc(open, func(o *Recording) bool {
		return o.claims() && o.FollowGuide && o.ChannelID == r.ChannelID && o.Programme.Start.Sub(p.Start).Abs() <= moveMax && r.Rule.Shows(o.Programme.Title)
	}) {
		return true // it may be this one
	}
	cfg := s.Config().Recording
	rec := &Recording{ID: "new", ChannelID: r.ChannelID, State: StateScheduled, AskedAt: now, Start: p.Start, End: p.End, PaddingBefore: cfg.PaddingBefore.Duration, PaddingAfter: cfg.PaddingAfter.Duration,
		source: r.source, limit: r.limit}
	if r.PaddingBefore != nil {
		rec.PaddingBefore = *r.PaddingBefore
	}
	if r.PaddingAfter != nil {
		rec.PaddingAfter = *r.PaddingAfter
	}
	rec.EffectiveStart, rec.EffectiveEnd = rec.wants()
	return s.hasRoom(open, rec, now)
}

// hasRoom says whether a series can book r.
func (s *Scheduler) hasRoom(open []*Recording, r *Recording, now time.Time) bool {
	return scheduled(open) < seriesLimit && s.fits(open, r, now)
}

// bookFor books a programme for a series, or finds the recording that has it
// already. Nil: there's no room, or the channel is gone.
func (s *Scheduler) bookFor(ctx context.Context, tx *sql.Tx, r *Series, open []*Recording, p ProgrammeRef, now time.Time) (*Recording, error) {
	req := Request{ChannelID: r.ChannelID, Programme: &p, PaddingBefore: r.PaddingBefore, PaddingAfter: r.PaddingAfter}
	var rec *Recording
	err := ErrNoChannel // until somebody has it
	for _, person := range r.People {
		if rec, err = s.book(ctx, tx, person.ID, req, now); !errors.Is(err, ErrNoChannel) {
			break
		}
	}
	if errors.Is(err, ErrNoChannel) || errors.Is(err, ErrNoProgramme) || errors.Is(err, ErrInvalid) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	wanted := rec
	same, err := s.same(ctx, open, rec)
	if err != nil {
		return nil, err
	}
	if same != nil {
		// With the longer padding of the two, if there's room for it.
		longer := *same
		longer.PaddingBefore, longer.PaddingAfter = max(same.PaddingBefore, rec.PaddingBefore), max(same.PaddingAfter, rec.PaddingAfter)
		if s.fits(slices.DeleteFunc(slices.Clone(open), func(o *Recording) bool { return o == same }), &longer, now) {
			if err := s.join(ctx, tx, open, same, rec, now); err != nil {
				return nil, err
			}
		}
		rec = same
	} else {
		rec.ByHand = false
		if !s.hasRoom(open, rec, now) {
			return nil, nil
		}
		if err := s.add(ctx, tx, open, rec, req, now); err != nil {
			return nil, err
		}
	}
	for _, person := range r.People {
		if err := want(ctx, tx, rec.ID, person.ID, false); err != nil {
			return nil, err
		}
	}
	return rec, r.note(ctx, tx, rec.ID, storedProgramme{wanted.Programme, wanted.Told}, series.Planned)
}

// note writes down what is to become of a showing, in place of what was said
// of it before.
func (r *Series) note(ctx context.Context, tx *sql.Tx, recording string, p storedProgramme, state series.State) error {
	is := r.showing(listed(p.entry(r.ChannelID)))
	rows, err := tx.QueryContext(ctx, `DELETE FROM series_episodes WHERE series_id = ? AND guide_start = ? AND title = ? AND state IN (?, ?) RETURNING coalesce(recording_id, '')`,
		r.ID, store.Time(is.Start), is.Title, string(series.Missing), string(series.Skipped))
	old, err := store.Strings(rows, err)
	if err != nil {
		return err
	}
	for _, id := range old {
		if id == "" {
			continue
		}
		if err := touch(ctx, tx, id); err != nil { // it's not of the series any more
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO series_episodes (series_id, recording_id, programme, guide_start, title, episode, version, state) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, store.Null(recording), document(p), store.Time(is.Start), is.Title, document(is.ID), episode.Version, string(state))
	if err != nil || recording == "" {
		return err
	}
	return touchBooking(ctx, tx, recording)
}

// fits says whether there's room for r next to open, without taking
// anybody's. It changes nothing.
func (s *Scheduler) fits(open []*Recording, r *Recording, now time.Time) bool {
	return s.crowded(open, nil, r, now) == nil
}

// crowded is the ConflictError if r doesn't fit, or nil. Those in blocked have
// no room anyway.
func (s *Scheduler) crowded(open []*Recording, blocked map[string][]*Recording, r *Recording, now time.Time) error {
	// Only padding gives way, so those a day away don't matter.
	near := slices.DeleteFunc(slices.Clone(open), func(o *Recording) bool {
		return o.End.Before(r.Start.Add(-24*time.Hour)) || o.Start.After(r.End.Add(24*time.Hour))
	})
	with := append(slices.Clone(near), r)
	before := s.unplaced(near, now)
	maps.Copy(before, blocked)
	return conflict(with, before, s.unplaced(with, now), r)
}

// giveWay makes room for r, which somebody has booked by hand: as many
// bookings that only series want as needed are called off, those of the
// youngest rule first. If that isn't enough, none is, and it's a
// ConflictError. Those in blocked had no room before r was changed.
func (s *Scheduler) giveWay(ctx context.Context, tx *sql.Tx, open []*Recording, blocked map[string][]*Recording, r *Recording, now time.Time) error {
	fits := func(open []*Recording) bool { return s.crowded(open, blocked, r, now) == nil }
	if fits(open) {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT recording_id FROM series_episodes WHERE state = 'planned' AND recording_id IS NOT NULL
		GROUP BY recording_id ORDER BY min(series_id) DESC, recording_id DESC`)
	ids, err := store.Strings(rows, err)
	if err != nil {
		return err
	}
	from, to := r.wants()
	var out []*Recording
	without := func(out []*Recording) []*Recording {
		return slices.DeleteFunc(slices.Clone(open), func(o *Recording) bool { return slices.Contains(out, o) })
	}
	for _, id := range ids {
		o := recordingOf(open, id)
		if o == nil || o.ByHand || !o.planned() || !o.Start.Add(-MaxPadding).Before(to) || !o.End.Add(MaxPadding).After(from) {
			continue
		}
		if out = append(out, o); fits(without(out)) {
			break
		}
	}
	if err := s.crowded(without(out), blocked, r, now); err != nil {
		return err
	}
	// Those that came along without being in the way stay.
	for _, o := range slices.Clone(out) {
		if fewer := slices.DeleteFunc(slices.Clone(out), func(x *Recording) bool { return x == o }); fits(without(fewer)) {
			out = fewer
		}
	}
	for _, o := range out {
		if err := s.withdraw(ctx, tx, o, now, series.Missing); err != nil {
			return err
		}
	}
	return nil
}

// withdraw deletes a booking that only series wanted. Its episodes get the
// state, or are forgotten without one.
func (s *Scheduler) withdraw(ctx context.Context, tx *sql.Tx, r *Recording, now time.Time, state series.State) error {
	err := touchBooking(ctx, tx, r.ID) // as long as its series are known
	if err != nil {
		return err
	}
	if state == "" {
		_, err = tx.ExecContext(ctx, `DELETE FROM series_episodes WHERE recording_id = ? AND state = ?`, r.ID, string(series.Planned))
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE series_episodes SET state = ? WHERE recording_id = ? AND state = ?`, string(state), r.ID, string(series.Planned))
	}
	if err != nil || !r.planned() {
		return err
	}
	s.Log.Info("a series' booking is withdrawn", "recording", r.ID)
	return r.take(ctx, tx, now, move{step: stepWithdraw})
}

// release takes those off a recording that hasn't begun who neither have
// booked it by hand nor have a series that still wants it. If nobody is left,
// it's withdrawn.
func (s *Scheduler) release(ctx context.Context, tx *sql.Tx, r *Recording, now time.Time) error {
	if r == nil || !r.planned() {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT person_id, NOT by_hand AND person_id NOT IN (SELECT person_id FROM series_people
		WHERE series_id IN (SELECT series_id FROM series_episodes WHERE recording_id = ?1 AND state = 'planned')) FROM recording_people WHERE recording_id = ?1`, r.ID)
	kept := false
	leaving, err := store.Collect(rows, err, func(row store.Scanner) (p string, err error) {
		var leaves bool
		if err = row.Scan(&p, &leaves); !leaves {
			p, kept = "", true
		}
		return p, err
	})
	if err != nil {
		return err
	}
	if !kept {
		return s.withdraw(ctx, tx, r, now, "")
	}
	for _, p := range leaving {
		if p == "" {
			continue
		}
		if err := leave(ctx, tx, r.ID, p); err != nil {
			return err
		}
	}
	return nil
}

// wholeWithin is how much can be missing at either end of a whole episode.
const wholeWithin = time.Minute

// whole says whether a recording was to have all of its programme. One that
// was started in the middle, or given other times, can be completed without.
func (r *Recording) whole() bool {
	if r.FollowGuide {
		return r.Origin != Now || !r.Start.After(r.GuideStart.Add(wholeWithin))
	}
	p := r.Programme
	return p == nil || !r.EffectiveStart.After(p.Start.Add(wholeWithin)) && !r.EffectiveEnd.Before(p.End.Add(-wholeWithin))
}

// settle notes in the series what became of a recording. What is withdrawn has
// been noted by then.
func settle(ctx context.Context, tx *sql.Tx, r *Recording, by step) error {
	state := series.Missing
	from := []series.State{series.Planned}
	switch by {
	case stepFail: // also if the files can't be made in the end
		from = append(from, series.Had)
	case stepCancel, stepDelete:
		state = series.Skipped
	case stepDefer, stepJoin, stepTidy:
		switch {
		case r.Status() == StatusCompleted && r.whole():
			state = series.Had
		case !r.StoppedAt.IsZero():
			state = series.Skipped
		}
	default:
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE series_episodes SET state = ? WHERE recording_id = ? AND state IN (SELECT value FROM json_each(?))`,
		string(state), r.ID, list(from))
	return err
}
