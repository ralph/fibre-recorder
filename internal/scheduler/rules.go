package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	_ "time/tzdata" // containers often have none

	"github.com/google/uuid"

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
	// For what is booked from now on; nil in it is the recorder's.
	PaddingBefore, PaddingAfter **time.Duration
}

// ComingShowing is a showing ahead, with its recording if there is one that
// the client may know of.
type ComingShowing struct {
	series.Decision
	Subtitle    string
	RecordingID string
}

const minutesOfDay = 24 * 60

// viewSeries prepares a rule for somebody, or reports that it's none of their
// business.
func (s *Scheduler) viewSeries(r *Series, by string) bool {
	return s.viewPeople(&r.People, &r.Mine, &r.shared, by)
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
	r.Title = strings.TrimSpace(r.Title)
	if err := checkTitle(r.Title); err != nil {
		return err
	}
	if r.Rule.At == nil && len(r.Rule.Days) > 0 {
		return invalid("days go with a time")
	}
	if slices.ContainsFunc(r.Rule.Days, func(d time.Weekday) bool { return d < time.Sunday || d > time.Saturday }) {
		return invalid("there is no such day")
	}
	if at := r.Rule.At; at != nil && (*at < 0 || *at >= minutesOfDay) {
		return invalid("there is no such time of day")
	}
	for _, p := range []*time.Duration{r.PaddingBefore, r.PaddingAfter} {
		if p == nil {
			continue
		}
		if err := checkPadding(*p); err != nil {
			return err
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
		programme := p.Programme
		r = &Series{ID: uuid.Must(uuid.NewV7()).String(), Title: tidy(episode.Title(programme.Title)), ChannelID: req.ChannelID, ChannelName: p.ChannelName,
			Rule:          series.Rule{Show: episode.Read(episode.Programme{Title: programme.Title}).Show, Family: req.Family, At: req.At, Days: req.Days, Zone: zone, Repeats: req.Repeats},
			PaddingBefore: req.PaddingBefore, PaddingAfter: req.PaddingAfter, CreatedAt: now, UpdatedAt: now}
		if req.Family {
			first, _, ok := episode.Family(programme.Title)
			if !ok {
				return invalid("the title isn't one of several with the same beginning")
			}
			r.Title, r.Rule.Show = tidy(episode.FamilyTitle(programme.Title)), first
		}
		if r.Rule.Show == "" {
			return invalid("the title says nothing")
		}
		// Also with a time, which may be taken away later.
		r.Rule.Evening = series.Evening(programme.Start.In(zone), programme.End.In(zone))
		if err := r.check(); err != nil {
			return err
		}
		all, err := findSeries(ctx, tx, `ORDER BY s.id`)
		if err != nil {
			return err
		}
		for _, o := range all {
			if o.ChannelID == r.ChannelID && o.Rule.Show == r.Rule.Show && o.Rule.Family == r.Rule.Family && o.Rule.Repeats == r.Rule.Repeats &&
				minutes(o.Rule.At) == minutes(r.Rule.At) && (r.Rule.At == nil || o.Rule.Zone.String() == zone.String()) && daysOf(o.Rule.Days) == daysOf(r.Rule.Days) && s.viewSeries(o, by) {
				r = o
				return s.joinSeries(ctx, tx, r, by, now)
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
		if err := s.joinSeries(ctx, tx, r, by, now); err != nil {
			return err
		}
		if err := s.noteOld(ctx, tx, r, by, now); err != nil {
			return err
		}
		return s.rerun(ctx, tx, r, occasion{first: &req.Programme}, now)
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
func (s *Scheduler) rerun(ctx context.Context, tx *sql.Tx, r *Series, why occasion, now time.Time) error {
	found, err := findSeries(ctx, tx, `WHERE s.id = ?`, r.ID) // with everybody who wants it
	if err != nil || len(found) == 0 {
		return err
	}
	open, err := findOpen(ctx, tx, now)
	if err != nil {
		return err
	}
	_, err = s.runRule(ctx, tx, found[0], s.guideOf(ctx, r.ChannelID, now), open, why, now)
	return err
}

// joinSeries makes a rule somebody's, too, with what it has booked.
func (s *Scheduler) joinSeries(ctx context.Context, tx *sql.Tx, r *Series, by string, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO series_people (series_id, person_id) VALUES (?, ?)`, r.ID, by); err != nil {
		return err
	}
	if err := touchSeries(ctx, tx, r.ID); err != nil {
		return err
	}
	booked, err := bookedBy(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	for _, id := range booked {
		if err := want(ctx, tx, id, by, false); err != nil {
			return err
		}
	}
	return nil
}

// bookedBy are the recordings that a rule has booked and that aren't over.
func bookedBy(ctx context.Context, tx *sql.Tx, id string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT recording_id FROM series_episodes WHERE series_id = ? AND state = 'planned' AND recording_id IS NOT NULL`, id)
	return store.Strings(rows, err)
}

// noteOld writes down the episodes that somebody has recorded before they
// made the rule, that are being recorded, or that are booked with times of
// their own: the rule finds only bookings that follow the guide.
func (s *Scheduler) noteOld(ctx context.Context, tx *sql.Tx, r *Series, by string, now time.Time) error {
	old, err := find(ctx, tx, now, `WHERE r.channel_id = ? AND r.state <> 'deleting' AND r.programme IS NOT NULL`, r.ChannelID)
	if err != nil {
		return err
	}
	for _, rec := range old {
		state := series.Had
		switch rec.Status() {
		case StatusCompleted:
		case StatusScheduled, StatusRecording, StatusFinalizing:
			if !rec.StoppedAt.IsZero() || rec.planned() && rec.FollowGuide {
				continue
			}
			state = series.Planned // settle says what becomes of it
		default:
			continue
		}
		if !rec.whole() || !r.Rule.Shows(rec.Programme.Title) || !s.view(rec, by) {
			continue
		}
		if rec.claims() {
			if err := want(ctx, tx, rec.ID, by, false); err != nil {
				return err
			}
		}
		if err := r.note(ctx, tx, rec.ID, storedProgramme{rec.Programme, rec.Told}, state); err != nil {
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
	open, err := find(ctx, s.DB, now, `WHERE state <> 'done' AND id IN (SELECT recording_id FROM series_episodes WHERE series_id = ? AND state = 'planned')`, id)
	if err != nil {
		return nil, nil, until, err
	}
	guide := s.guideOf(ctx, r.ChannelID, now)
	subtitles := map[slot]string{}
	for _, p := range guide.programmes {
		until = later(until, p.End)
		subtitles[slotOf(p.Start, p.Title)] = p.Subtitle
	}
	o, err := s.look(ctx, s.DB, r, guide, open, occasion{}, now)
	if err != nil {
		return nil, nil, until, err
	}
	// What has no recording by now has no room.
	for _, d := range r.Rule.Decide(o.ahead, o.seen, o.past, func(series.Showing) bool { return false }) {
		c := ComingShowing{Decision: d, Subtitle: subtitles[slotOf(d.Start, d.Title)]}
		if rec := recordingOf(open, d.Ref); rec != nil && s.view(rec, by) {
			c.RecordingID = rec.ID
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
			r.PaddingBefore = *c.PaddingBefore
		}
		if c.PaddingAfter != nil {
			r.PaddingAfter = *c.PaddingAfter
		}
		if err := r.check(); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE series SET title = ?, at_minute = ?, days = ?, repeats = ?, padding_before = ?, padding_after = ?, updated_at = ? WHERE id = ?`,
			r.Title, minutes(r.Rule.At), daysOf(r.Rule.Days), r.Rule.Repeats, seconds(r.PaddingBefore), seconds(r.PaddingAfter), store.Time(now), id); err != nil {
			return err
		}
		if err := touchAllOf(ctx, tx, id); err != nil {
			return err
		}
		return s.rerun(ctx, tx, r, occasion{changed: c.At != nil || c.AnyTime || c.Days != nil || c.Repeats != nil}, now)
	})
	if err != nil {
		return nil, err
	}
	s.poke()
	return s.loadSeries(ctx, s.DB, by, id)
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
		booked, err := bookedBy(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := touchAllOf(ctx, tx, id); err != nil {
			return err
		}
		if r.shared {
			_, err = tx.ExecContext(ctx, `DELETE FROM series_people WHERE series_id = ? AND person_id = ?`, id, by)
		} else {
			_, err = tx.ExecContext(ctx, `DELETE FROM series WHERE id = ?`, id)
		}
		if err != nil {
			return err
		}
		open, err := findOpen(ctx, tx, now)
		if err != nil {
			return err
		}
		for _, id := range booked {
			if err := s.release(ctx, tx, recordingOf(open, id), now); err != nil {
				return err
			}
		}
		return nil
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
		o, err := s.look(ctx, tx, r, s.guideOf(ctx, r.ChannelID, now), open, occasion{}, now)
		if err != nil {
			return err
		}
		if err := o.save(ctx, tx, id, now); err != nil {
			return err
		}
		rec := recordingOf(open, o.planned(p.Start, p.Title))
		entry := storedProgramme{programmeOf(&p), s.told(ctx, &p)}
		if record {
			if rec != nil { // now it stays, also without the series
				return want(ctx, tx, rec.ID, by, true)
			}
			req := Request{ChannelID: r.ChannelID, Programme: &ref, PaddingBefore: r.PaddingBefore, PaddingAfter: r.PaddingAfter}
			if rec, _, err = s.enter(ctx, tx, by, req, now); err != nil {
				return err
			}
			for _, other := range r.People {
				if err := want(ctx, tx, rec.ID, other.ID, false); err != nil {
					return err
				}
			}
			return r.note(ctx, tx, rec.ID, entry, series.Planned)
		}
		if rec == nil {
			return r.note(ctx, tx, "", entry, series.Skipped)
		}
		if !rec.planned() {
			return fmt.Errorf("%w: the recording has begun; stop it instead", ErrState)
		}
		if !s.view(rec, by) {
			return nil // they have given it up already; it's others'
		}
		if rec.shared {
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
