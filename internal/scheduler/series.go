package scheduler

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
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
	recording string // empty if it's deleted, or there was none
	programme storedProgramme
	start     time.Time // where the guide has it
	stored    time.Time // where it had it before
	state     series.State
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

func findEpisodes(ctx context.Context, q querier, id string) ([]*seriesEpisode, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, coalesce(recording_id, ''), programme, guide_start, state FROM series_episodes WHERE series_id = ? ORDER BY guide_start, id`, id)
	return store.Collect(rows, err, func(row store.Scanner) (*seriesEpisode, error) {
		e := &seriesEpisode{}
		err := row.Scan(&e.id, &e.recording, parsed{&e.programme}, moment{&e.start}, &e.state)
		e.stored = e.start
		return e, err
	})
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

// runSeries books what the rules want, the oldest rule first, and calls off
// what is gone. open is every recording with something left to do; it returns
// them with the new ones.
func (s *Scheduler) runSeries(ctx context.Context, tx *sql.Tx, open []*Recording, now time.Time) ([]*Recording, error) {
	rules, err := findSeries(ctx, tx, `ORDER BY s.id`)
	if err != nil {
		return nil, err
	}
	guides := map[string][]library.Programme{} // rules share channels
	for _, r := range rules {
		guide, ok := guides[r.ChannelID]
		if !ok {
			guide = s.guideOf(ctx, r)
			guides[r.ChannelID] = guide
		}
		if open, err = s.runRule(ctx, tx, r, guide, open, nil, now); err != nil {
			return nil, err
		}
	}
	return open, nil
}

// guideOf is what a rule's channel has, or nothing if it can't all be read:
// then the rule waits.
func (s *Scheduler) guideOf(ctx context.Context, r *Series) []library.Programme {
	now := s.now()
	guide, err := s.Library.Listing(ctx, r.ChannelID, now.Add(-24*time.Hour), now.Add(guideReach))
	if err != nil {
		s.Log.Error("the guide can't be read for a series", "series", r.ID, "err", err)
		s.series.Store(true)
		return nil
	}
	return guide
}

// outlook is a rule and the guide, before anything is decided.
type outlook struct {
	ahead      []series.Showing
	programmes map[slot]library.Programme // the show's, by start and title
	seen       []series.Showing           // also those that the guide has dropped since
	episodes   []*seriesEpisode
	past       []series.Past // of the episodes, where they are now
	gone       []*seriesEpisode
}

// slot is what identifies a programme of a channel.
type slot struct {
	start int64
	title string
}

func slotOf(start time.Time, title string) slot { return slot{start.UnixNano(), title} }

// showing is a programme as the rule's show has it.
func (r *Series) showing(p library.Programme) series.Showing {
	e := episode.Read(episode.Programme{Title: p.Title, Subtitle: p.Subtitle, Description: p.Description, Episode: p.Episode})
	if r.Rule.Family && e.ID.Name == "" {
		_, e.ID.Name, _ = episode.Family(p.Title)
	}
	return series.Showing{Title: p.Title, Start: p.Start, End: p.End, Repeat: e.Repeat, ID: e.ID}
}

// look reads what there is to decide on for a rule. first is the programme it
// was made from, which may be on already. It writes nothing.
func (s *Scheduler) look(ctx context.Context, q querier, r *Series, guide []library.Programme, open []*Recording, first *ProgrammeRef, now time.Time) (*outlook, error) {
	o := &outlook{programmes: map[slot]library.Programme{}}
	for _, p := range guide {
		if !r.Rule.Shows(p.Title) {
			continue
		}
		showing := r.showing(p)
		o.programmes[slotOf(p.Start, p.Title)] = p
		o.seen = append(o.seen, showing)
		if p.Start.After(now) || first != nil && p.End.After(now) && p.Start.Equal(first.Start) && p.Title == first.Title {
			o.ahead = append(o.ahead, showing)
		}
	}
	before, err := seenBefore(ctx, q, r.ID, now)
	if err != nil {
		return nil, err
	}
	for at, showing := range before {
		if _, ok := o.programmes[at]; !ok {
			o.seen = append(o.seen, showing)
		}
	}
	slices.SortFunc(o.seen, func(a, b series.Showing) int { return cmp.Or(a.Start.Compare(b.Start), cmp.Compare(a.Title, b.Title)) })
	if o.episodes, err = findEpisodes(ctx, q, r.ID); err != nil {
		return nil, err
	}
	for _, e := range o.episodes {
		p := e.programme.Programme
		is := library.Programme{ChannelID: r.ChannelID, Title: p.Title, Subtitle: p.Subtitle, Description: p.Description, Episode: p.Episode,
			Start: e.start, End: e.start.Add(p.End.Sub(p.Start))}
		if (e.state == series.Planned || e.state == series.Skipped) && is.End.After(now) {
			rec := recordingOf(open, e.recording)
			if rec == nil {
				rec = &Recording{ChannelID: r.ChannelID, Programme: p, Told: e.programme.Told, FollowGuide: true, GuideStart: e.start, Start: is.Start, End: is.End, State: StateScheduled}
			}
			best, ambiguous := rec.in(between(guide, p.Start.Add(-moveMax), p.Start.Add(moveMax)))
			switch {
			case ambiguous:
			case best != nil:
				is = *best
			case e.state == series.Planned && rec.planned() && !rec.ByHand && occupied(guide, rec.Start, rec.End):
				o.gone = append(o.gone, e)
				continue
			}
		}
		e.start = is.Start
		o.past = append(o.past, series.Past{Showing: r.showing(is), State: e.state})
	}
	return o, nil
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

// remember writes down what the guide has of a rule's show once it's on, as
// the guide itself forgets it after a day.
func (o *outlook) remember(ctx context.Context, tx *sql.Tx, id string, now time.Time) error {
	for _, p := range o.seen {
		if p.Start.After(now) {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO series_showings (series_id, start, end, title, episode, version) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT DO UPDATE SET end = excluded.end, episode = excluded.episode, version = excluded.version
			WHERE end <> excluded.end OR episode <> excluded.episode OR version <> excluded.version`,
			id, store.Time(p.Start), store.Time(p.End), p.Title, document(p.ID), episode.Version); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM series_showings WHERE series_id = ? AND start < ?`, id, store.Time(now.Add(-keepShowings)))
	return err
}

// runRule books what one rule wants. first is as for look.
func (s *Scheduler) runRule(ctx context.Context, tx *sql.Tx, r *Series, guide []library.Programme, open []*Recording, first *ProgrammeRef, now time.Time) ([]*Recording, error) {
	if len(guide) == 0 {
		return open, nil // it has none, or it's broken: everything stays
	}
	o, err := s.look(ctx, tx, r, guide, open, first, now)
	if err != nil {
		return nil, err
	}
	if err := o.remember(ctx, tx, r.ID, now); err != nil {
		return nil, err
	}
	for _, e := range o.episodes {
		if !e.start.Equal(e.stored) {
			if _, err := tx.ExecContext(ctx, `UPDATE series_episodes SET guide_start = ? WHERE id = ?`, store.Time(e.start), e.id); err != nil {
				return nil, err
			}
		}
	}
	for _, e := range o.gone {
		if err := s.withdraw(ctx, tx, recordingOf(open, e.recording), now, ""); err != nil {
			return nil, err
		}
	}
	var failed error
	r.Rule.Decide(o.ahead, o.seen, o.past, func(p series.Showing) bool {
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
	return open, failed
}

// mayFit says whether it's worth trying to book a showing, without asking the
// database: that is most of the work when many have no room.
func (s *Scheduler) mayFit(open []*Recording, r *Series, p series.Showing, now time.Time) bool {
	if slices.ContainsFunc(open, func(o *Recording) bool {
		return o.claims() && o.FollowGuide && o.ChannelID == r.ChannelID && o.Programme.Start.Sub(p.Start).Abs() <= moveMax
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
	scheduled := 0
	for _, o := range open {
		if o.planned() {
			scheduled++
		}
	}
	return scheduled < seriesLimit && s.fits(open, r, now)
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
		if err := want(ctx, tx, rec.ID, person.ID); err != nil {
			return nil, err
		}
	}
	return rec, note(ctx, tx, r.ID, rec.ID, storedProgramme{wanted.Programme, wanted.Told}, series.Planned)
}

// note writes down what is to become of a showing, in place of what was said
// of it before.
func note(ctx context.Context, tx *sql.Tx, id, recording string, p storedProgramme, state series.State) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM series_episodes WHERE series_id = ? AND guide_start = ? AND state IN (?, ?) AND programme ->> 'title' = ?`,
		id, store.Time(p.Start), string(series.Missing), string(series.Skipped), p.Title); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO series_episodes (series_id, recording_id, programme, guide_start, state) VALUES (?, ?, ?, ?, ?)`,
		id, store.Null(recording), document(p), store.Time(p.Start), string(state))
	return err
}

// fits says whether there's room for r next to open, without taking
// anybody's. It changes nothing.
func (s *Scheduler) fits(open []*Recording, r *Recording, now time.Time) bool {
	// Only padding gives way, so those a day away don't matter.
	open = slices.DeleteFunc(slices.Clone(open), func(o *Recording) bool {
		return o.End.Before(r.Start.Add(-24*time.Hour)) || o.Start.After(r.End.Add(24*time.Hour))
	})
	return conflict(append(slices.Clone(open), r), s.unplaced(open, now), s.unplaced(append(slices.Clone(open), r), now), r) == nil
}

// giveWay makes room for r, which somebody has booked by hand: as many
// bookings that only series want as needed are called off, those of the
// youngest rule first. If that isn't enough, none is, and it's a
// ConflictError.
func (s *Scheduler) giveWay(ctx context.Context, tx *sql.Tx, open []*Recording, r *Recording, now time.Time) error {
	if s.fits(open, r, now) {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT recording_id FROM series_episodes WHERE state = ? AND recording_id IS NOT NULL
		GROUP BY recording_id ORDER BY min(series_id) DESC, recording_id DESC`, string(series.Planned))
	ids, err := store.Collect(rows, err, func(row store.Scanner) (id string, err error) { err = row.Scan(&id); return id, err })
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
		if out = append(out, o); s.fits(without(out), r, now) {
			break
		}
	}
	rest := without(out)
	if !s.fits(rest, r, now) {
		with := append(slices.Clone(rest), r)
		return conflict(with, s.unplaced(rest, now), s.unplaced(with, now), r)
	}
	// Those that came along without being in the way stay.
	for _, o := range slices.Clone(out) {
		if fewer := slices.DeleteFunc(slices.Clone(out), func(x *Recording) bool { return x == o }); s.fits(without(fewer), r, now) {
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
	var err error
	if state == "" {
		_, err = tx.ExecContext(ctx, `DELETE FROM series_episodes WHERE recording_id = ? AND state = ?`, r.ID, string(series.Planned))
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE series_episodes SET state = ? WHERE recording_id = ? AND state = ?`, string(state), r.ID, string(series.Planned))
	}
	if err != nil || !r.planned() {
		return err
	}
	s.Log.Info("a series' booking is withdrawn", "recording", r.ID)
	return r.take(ctx, tx, now, move{step: stepDelete})
}

// settle notes in the series what became of a recording.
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
		case r.Status() == StatusCompleted:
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
