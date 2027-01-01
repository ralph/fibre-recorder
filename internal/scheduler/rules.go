package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"
	_ "time/tzdata" // containers often have none
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/ralph/fibre-recorder/internal/auth"
	"github.com/ralph/fibre-recorder/internal/episode"
	"github.com/ralph/fibre-recorder/internal/library"
	"github.com/ralph/fibre-recorder/internal/series"
	"github.com/ralph/fibre-recorder/internal/store"
)

// What clients do with series rules (decision 58).

// MaxSeries is how many rules there can be.
const MaxSeries = 200

var (
	ErrNoSeries      = errors.New("there is no such series")
	ErrTooManySeries = fmt.Errorf("there can be at most %d series", MaxSeries)
)

// SeriesRequest is a rule that somebody makes from a programme.
type SeriesRequest struct {
	ChannelID string
	Programme ProgrammeRef // the show is its title's
	// Family takes every show whose title begins like this one's, up to the
	// colon or dash.
	Family bool
	At     *series.Clock // nil: at any time
	Days   []time.Weekday
	// Zone is the IANA name of the time zone for At.
	Zone    string
	Repeats bool
	// The padding; default from the settings.
	PaddingBefore, PaddingAfter *time.Duration
}

// SeriesChange is what a client can change. Nil fields stay.
type SeriesChange struct {
	Title   *string
	At      *series.Clock
	AnyTime bool // takes the time away
	Days    *[]time.Weekday
	Repeats *bool
	// For what is booked from now on.
	PaddingBefore, PaddingAfter *time.Duration
}

// ComingShowing is a showing ahead, with its recording if there is one.
type ComingShowing struct {
	series.Decision
	RecordingID string
}

// An evening show starts in these hours and isn't short.
const (
	eveningFrom  = series.Clock(20 * 60)
	eveningTo    = series.Clock(22*60 + 30)
	eveningShow  = 40 * time.Minute
	minutesOfDay = 24 * 60
)

func clockOf(t time.Time) series.Clock { return series.Clock(t.Hour()*60 + t.Minute()) }

// viewSeries prepares a rule for somebody, or reports that it's none of their
// business.
func (s *Scheduler) viewSeries(r *Series, by string) bool {
	r.Mine = slices.ContainsFunc(r.People, func(p auth.Person) bool { return p.ID == by })
	if !s.separate(by) {
		return true
	}
	r.shared = r.shared || len(r.People) > 1
	r.People = slices.DeleteFunc(r.People, func(p auth.Person) bool { return p.ID != by })
	return r.Mine
}

// loadSeries returns a rule as somebody sees it.
func (s *Scheduler) loadSeries(ctx context.Context, q querier, by, id string) (*Series, error) {
	found, err := findSeries(ctx, q, `WHERE s.id = ?`, id)
	if err != nil {
		return nil, err
	}
	if len(found) == 0 || !s.viewSeries(found[0], by) {
		return nil, ErrNoSeries
	}
	return found[0], nil
}

// check says what's wrong with a rule.
func (r *Series) check() error {
	if r.Title == "" || utf8.RuneCountInString(r.Title) > MaxTitle {
		return invalid("the title is empty or too long")
	}
	if r.Rule.At == nil && len(r.Rule.Days) > 0 {
		return invalid("days go with a time")
	}
	if at := r.Rule.At; at != nil && (*at < 0 || *at >= minutesOfDay) {
		return invalid("there is no such time of day")
	}
	for _, p := range []*time.Duration{r.PaddingBefore, r.PaddingAfter} {
		if p != nil && (*p < 0 || *p > MaxPadding) {
			return invalid("the padding has to be between 0 and %v", MaxPadding)
		}
	}
	return nil
}

// daysOf is days as the database has them.
func daysOf(days []time.Weekday) (bits int) {
	for _, d := range days {
		bits |= 1 << d
	}
	return bits
}

func minutes(c *series.Clock) any {
	if c == nil {
		return nil
	}
	return int(*c)
}

func seconds(d *time.Duration) any {
	if d == nil {
		return nil
	}
	return int64(*d / time.Second)
}

// CreateSeries makes a rule and books what it wants. If there's the same one
// already, somebody joins it, and created is false.
func (s *Scheduler) CreateSeries(ctx context.Context, by string, req SeriesRequest) (r *Series, created bool, err error) {
	if req.Zone == "" || req.Zone == "Local" {
		return nil, false, invalid("a series needs a time zone")
	}
	zone, err := time.LoadLocation(req.Zone)
	if err != nil {
		return nil, false, invalid("there is no time zone %q", req.Zone)
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		// It says what's wrong with the channel, the programme and the padding.
		p, err := s.book(ctx, tx, by, Request{ChannelID: req.ChannelID, Programme: &req.Programme, PaddingBefore: req.PaddingBefore, PaddingAfter: req.PaddingAfter}, now)
		if err != nil {
			return err
		}
		title := p.Programme.Title
		r = &Series{ID: uuid.Must(uuid.NewV7()).String(), Title: episode.Title(title, req.Family), ChannelID: req.ChannelID, ChannelName: p.ChannelName,
			Rule:          series.Rule{Show: episode.Read(episode.Programme{Title: title}).Show, Family: req.Family, At: req.At, Days: req.Days, Zone: zone, Repeats: req.Repeats},
			PaddingBefore: req.PaddingBefore, PaddingAfter: req.PaddingAfter, CreatedAt: now, UpdatedAt: now}
		if req.Family {
			first, _, ok := episode.Family(title)
			if !ok {
				return invalid("the title isn't one of several with the same beginning")
			}
			r.Rule.Show = first
		}
		if r.Rule.Show == "" {
			return invalid("the title says nothing")
		}
		if at := clockOf(p.Programme.Start.In(zone)); req.At == nil && at >= eveningFrom && at <= eveningTo && p.Programme.End.Sub(p.Programme.Start) >= eveningShow {
			r.Rule.Evening = &at
		}
		if err := r.check(); err != nil {
			return err
		}
		all, err := findSeries(ctx, tx, `ORDER BY s.id`)
		if err != nil {
			return err
		}
		for _, o := range all {
			if o.ChannelID == r.ChannelID && o.Rule.Show == r.Rule.Show && o.Rule.Family == r.Rule.Family && o.Rule.Repeats == r.Rule.Repeats &&
				minutes(o.Rule.At) == minutes(r.Rule.At) && daysOf(o.Rule.Days) == daysOf(r.Rule.Days) && s.viewSeries(o, by) {
				r = o
				return s.joinSeries(ctx, tx, r, by)
			}
		}
		if len(all) >= MaxSeries {
			return ErrTooManySeries
		}
		created = true
		if _, err := tx.ExecContext(ctx, `INSERT INTO series (id, title, show, family, channel_id, at_minute, days, zone, evening_minute, repeats, padding_before, padding_after, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, r.ID, r.Title, r.Rule.Show, r.Rule.Family, r.ChannelID, minutes(r.Rule.At), daysOf(r.Rule.Days), req.Zone,
			minutes(r.Rule.Evening), r.Rule.Repeats, seconds(r.PaddingBefore), seconds(r.PaddingAfter), store.Time(now), store.Time(now)); err != nil {
			return err
		}
		if err := s.joinSeries(ctx, tx, r, by); err != nil {
			return err
		}
		if err := s.noteOld(ctx, tx, r, by, now); err != nil {
			return err
		}
		return s.rerun(ctx, tx, r, &req.Programme, now)
	})
	if err != nil {
		return nil, false, err
	}
	s.Log.Info("a series is wanted", "series", r.ID, "new", created)
	s.poke()
	r, err = s.loadSeries(ctx, s.DB, by, r.ID)
	return r, created, err
}

// rerun runs one rule after somebody changed it.
func (s *Scheduler) rerun(ctx context.Context, tx *sql.Tx, r *Series, first *ProgrammeRef, now time.Time) error {
	found, err := findSeries(ctx, tx, `WHERE s.id = ?`, r.ID) // with everybody who wants it
	if err != nil || len(found) == 0 {
		return err
	}
	open, err := findOpen(ctx, tx, now)
	if err != nil {
		return err
	}
	_, err = s.runRule(ctx, tx, found[0], s.guideOf(ctx, found[0]), open, first, now)
	return err
}

// joinSeries makes a rule somebody's, too, with what it has booked.
func (s *Scheduler) joinSeries(ctx context.Context, tx *sql.Tx, r *Series, by string) error {
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO series_people (series_id, person_id) VALUES (?, ?)`, r.ID, by); err != nil {
		return err
	}
	episodes, err := findEpisodes(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	for _, e := range episodes {
		if e.state == series.Planned && e.recording != "" {
			if err := want(ctx, tx, e.recording, by); err != nil {
				return err
			}
		}
	}
	return nil
}

// noteOld writes down the episodes that somebody has recorded before they
// made the rule.
func (s *Scheduler) noteOld(ctx context.Context, tx *sql.Tx, r *Series, by string, now time.Time) error {
	old, err := find(ctx, tx, now, `WHERE r.channel_id = ? AND r.state = 'done' AND r.programme IS NOT NULL`, r.ChannelID)
	if err != nil {
		return err
	}
	for _, rec := range old {
		if rec.Status() != StatusCompleted || !r.Rule.Shows(rec.Programme.Title) || !s.view(rec, by) {
			continue
		}
		if err := note(ctx, tx, r.ID, rec.ID, storedProgramme{rec.Programme, rec.Told}, series.Had); err != nil {
			return err
		}
	}
	return nil
}

// ListSeries returns up to limit of the rules that somebody may see, after the
// id after, oldest first.
func (s *Scheduler) ListSeries(ctx context.Context, by, after string, limit int) ([]*Series, error) {
	where, args := `WHERE s.id > ?`, []any{after}
	if s.separate(by) {
		where += ` AND EXISTS (SELECT 1 FROM series_people WHERE series_id = s.id AND person_id = ?)`
		args = append(args, by)
	}
	all, err := findSeries(ctx, s.DB, where+` ORDER BY s.id LIMIT ?`, append(args, limit)...)
	for _, r := range all {
		s.viewSeries(r, by)
	}
	return all, err
}

// GetSeries returns a rule, its showings ahead, and until when the guide
// goes.
func (s *Scheduler) GetSeries(ctx context.Context, by, id string) (r *Series, coming []ComingShowing, until time.Time, err error) {
	if r, err = s.loadSeries(ctx, s.DB, by, id); err != nil {
		return nil, nil, until, err
	}
	now := s.now()
	open, err := findOpen(ctx, s.DB, now)
	if err != nil {
		return nil, nil, until, err
	}
	guide := s.guideOf(ctx, r)
	for _, p := range guide {
		until = later(until, p.End)
	}
	o, err := s.look(ctx, s.DB, r, guide, open, nil, now)
	if err != nil {
		return nil, nil, until, err
	}
	// What has no recording by now has no room.
	for _, d := range r.Rule.Decide(o.ahead, o.seen, o.past, func(series.Showing) bool { return false }) {
		c := ComingShowing{Decision: d}
		for _, e := range o.episodes {
			if e.state == series.Planned && e.start.Equal(d.Start) {
				c.RecordingID = e.recording
			}
		}
		coming = append(coming, c)
	}
	return r, coming, until, nil
}

// errSharedSeries is a change to a rule that others want as it is.
var errSharedSeries = fmt.Errorf("%w: others want this series, too; delete it to leave it to them", ErrState)

// UpdateSeries changes a rule. What it has booked and doesn't want any more is
// called off.
func (s *Scheduler) UpdateSeries(ctx context.Context, by, id string, c SeriesChange) (r *Series, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		if r, err = s.loadSeries(ctx, tx, by, id); err != nil {
			return err
		}
		if r.shared {
			return errSharedSeries
		}
		if c.Title != nil {
			r.Title = *c.Title
		}
		if c.At != nil {
			r.Rule.At = c.At
		}
		if c.AnyTime {
			r.Rule.At, r.Rule.Days = nil, nil
		}
		if c.Days != nil {
			r.Rule.Days = *c.Days
		}
		if c.Repeats != nil {
			r.Rule.Repeats = *c.Repeats
		}
		if c.PaddingBefore != nil {
			r.PaddingBefore = c.PaddingBefore
		}
		if c.PaddingAfter != nil {
			r.PaddingAfter = c.PaddingAfter
		}
		if err := r.check(); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE series SET title = ?, at_minute = ?, days = ?, repeats = ?, padding_before = ?, padding_after = ?, updated_at = ? WHERE id = ?`,
			r.Title, minutes(r.Rule.At), daysOf(r.Rule.Days), r.Rule.Repeats, seconds(r.PaddingBefore), seconds(r.PaddingAfter), store.Time(now), id); err != nil {
			return err
		}
		if c.At != nil || c.AnyTime || c.Days != nil || c.Repeats != nil {
			if err := s.prune(ctx, tx, r, now); err != nil {
				return err
			}
		}
		return s.rerun(ctx, tx, r, nil, now)
	})
	if err != nil {
		return nil, err
	}
	s.poke()
	return s.loadSeries(ctx, s.DB, by, id)
}

// prune calls off what a rule has booked and wouldn't book now.
func (s *Scheduler) prune(ctx context.Context, tx *sql.Tx, r *Series, now time.Time) error {
	open, err := findOpen(ctx, tx, now)
	if err != nil {
		return err
	}
	o, err := s.look(ctx, tx, r, s.guideOf(ctx, r), open, nil, now)
	if err != nil {
		return err
	}
	booked := map[slot]*seriesEpisode{}
	for _, e := range o.episodes {
		if rec := recordingOf(open, e.recording); e.state == series.Planned && rec != nil && rec.planned() && !rec.ByHand {
			booked[slotOf(e.start, "")] = e
		}
	}
	// Decide as if these weren't booked yet, but nothing else had room.
	past := slices.DeleteFunc(slices.Clone(o.past), func(p series.Past) bool {
		return p.State == series.Planned && booked[slotOf(p.Start, "")] != nil
	})
	for _, d := range r.Rule.Decide(o.ahead, o.seen, past, func(p series.Showing) bool { return booked[slotOf(p.Start, "")] != nil }) {
		if e := booked[slotOf(d.Start, "")]; e != nil && d.Reason != series.Record {
			if err := s.unbook(ctx, tx, r, open, e, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// unbook takes back what a rule has booked, if nobody else wants it.
func (s *Scheduler) unbook(ctx context.Context, tx *sql.Tx, r *Series, open []*Recording, e *seriesEpisode, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM series_episodes WHERE id = ?`, e.id); err != nil {
		return err
	}
	rec := recordingOf(open, e.recording)
	if rec == nil || !rec.planned() || rec.ByHand {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT person_id FROM series_people WHERE series_id IN (SELECT series_id FROM series_episodes WHERE recording_id = ? AND state = ?)`,
		rec.ID, string(series.Planned))
	others, err := store.Collect(rows, err, func(row store.Scanner) (p string, err error) { err = row.Scan(&p); return p, err })
	if err != nil {
		return err
	}
	if len(others) == 0 {
		return s.withdraw(ctx, tx, rec, now, "")
	}
	for _, p := range r.People {
		if !slices.Contains(others, p.ID) {
			if err := leave(ctx, tx, rec.ID, p.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// DeleteSeries ends a rule. Recordings stay, but those that it has booked and
// that haven't begun are called off. If everybody has their own and others
// want this one, too, it's only taken from this person.
func (s *Scheduler) DeleteSeries(ctx context.Context, by, id string) error {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		r, err := s.loadSeries(ctx, tx, by, id)
		if err != nil {
			return err
		}
		if r.shared {
			_, err := tx.ExecContext(ctx, `DELETE FROM series_people WHERE series_id = ? AND person_id = ?`, id, by)
			return err
		}
		open, err := findOpen(ctx, tx, now)
		if err != nil {
			return err
		}
		episodes, err := findEpisodes(ctx, tx, id)
		if err != nil {
			return err
		}
		for _, e := range episodes {
			if e.state == series.Planned {
				if err := s.unbook(ctx, tx, r, open, e, now); err != nil {
					return err
				}
			}
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM series WHERE id = ?`, id)
		return err
	})
	if err != nil {
		return err
	}
	s.Log.Info("a series is ended", "series", id)
	s.poke()
	return nil
}

// SetShowing has one showing of a series recorded after all, as if booked by
// hand, or not.
func (s *Scheduler) SetShowing(ctx context.Context, by, id string, ref ProgrammeRef, record bool) error {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		r, err := s.loadSeries(ctx, tx, by, id)
		if err != nil {
			return err
		}
		if !r.Rule.Shows(ref.Title) {
			return invalid("the programme isn't of this series")
		}
		p, err := s.Library.Programme(ctx, r.ChannelID, ref.Start, ref.Title)
		if errors.Is(err, library.ErrNotFound) {
			return ErrNoProgramme
		}
		if err != nil {
			return err
		}
		if !p.End.After(now) {
			return invalid("the programme is over")
		}
		open, err := findOpen(ctx, tx, now)
		if err != nil {
			return err
		}
		o, err := s.look(ctx, tx, r, s.guideOf(ctx, r), open, nil, now)
		if err != nil {
			return err
		}
		var rec *Recording
		for _, e := range o.episodes {
			if e.state == series.Planned && e.start.Equal(p.Start) {
				rec = recordingOf(open, e.recording)
			}
		}
		if record {
			if rec != nil {
				return nil // it is already
			}
			req := Request{ChannelID: r.ChannelID, Programme: &ref, PaddingBefore: r.PaddingBefore, PaddingAfter: r.PaddingAfter}
			if rec, _, err = s.enter(ctx, tx, by, req, now); err != nil {
				return err
			}
			for _, other := range r.People {
				if err := want(ctx, tx, rec.ID, other.ID); err != nil {
					return err
				}
			}
			return s.set(ctx, tx, r, o, p, rec.ID, series.Planned)
		}
		if rec == nil {
			return s.set(ctx, tx, r, o, p, "", series.Skipped)
		}
		if !rec.planned() {
			return fmt.Errorf("%w: the recording has begun; stop it instead", ErrState)
		}
		if s.view(rec, by); rec.shared {
			return leave(ctx, tx, rec.ID, by)
		}
		return rec.take(ctx, tx, now, move{step: stepDelete}) // which notes that it's skipped
	})
	if err != nil {
		return s.discreet(err, by)
	}
	s.poke()
	return nil
}

// set writes down what somebody decided on a showing, in place of what was
// there.
func (s *Scheduler) set(ctx context.Context, tx *sql.Tx, r *Series, o *outlook, p library.Programme, recording string, state series.State) error {
	for _, e := range o.episodes {
		if (e.state == series.Skipped || e.state == series.Missing) && e.start.Equal(p.Start) {
			if _, err := tx.ExecContext(ctx, `DELETE FROM series_episodes WHERE id = ?`, e.id); err != nil {
				return err
			}
		}
	}
	return note(ctx, tx, r.ID, recording, storedProgramme{programmeOf(&p), s.told(ctx, &p)}, state)
}
