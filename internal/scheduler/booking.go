package scheduler

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ralph/fibre-recorder/internal/finalize"
	"github.com/ralph/fibre-recorder/internal/library"
	"github.com/ralph/fibre-recorder/internal/store"

	"github.com/google/uuid"
)

// Limits on what clients send.
const (
	MaxTitle     = 200
	MaxPadding   = 2 * time.Hour
	MaxKey       = 200
	MaxScheduled = 1000
	minNow       = time.Minute
	keepKeys     = 24 * time.Hour
)

var (
	ErrNotFound    = errors.New("not found")
	ErrNoChannel   = errors.New("no such channel")
	ErrNoProgramme = errors.New("the guide has no such programme")
	ErrInvalid     = errors.New("invalid input") // wrapped with the problem
	ErrTooMany     = fmt.Errorf("at most %d recordings can be scheduled", MaxScheduled)
	// ErrState is a change that the recording's status doesn't allow.
	ErrState = errors.New("not possible in this status") // wrapped with the problem
	// ErrKeyReused is an idempotency key that was used for another booking.
	ErrKeyReused = errors.New("the idempotency key was used for another booking, or its recording is deleted")
)

// ConflictError is a booking there's no room for.
type ConflictError struct {
	Recordings []*Recording
	Others     int // those in the way that aren't for the client to see
}

func (e *ConflictError) Error() string { return "too many recordings at the same time" }

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// Request is a booking. Exactly one of Programme, Start and Now says what to
// record.
type Request struct {
	ChannelID string
	Title     string // default: the programme's, else the channel's
	// Programme is the guide's entry with this start and title.
	Programme *ProgrammeRef
	// Start and End are the times, without padding. With Now, End is
	// optional.
	Start, End time.Time
	// Now starts at once: until End, for Duration, or else as long as the
	// programme that is on.
	Now      bool
	Duration time.Duration
	// FollowGuide is whether a programme's recording moves with it; default
	// true.
	FollowGuide *bool
	// The padding; default from the settings.
	PaddingBefore, PaddingAfter *time.Duration
}

// ProgrammeRef identifies a programme on a channel.
type ProgrammeRef struct {
	Start time.Time
	Title string
}

// Create books a recording for somebody. It isn't a new one (created false)
// if there is one already that follows the programme, or if it's the same
// request again, with the same key.
func (s *Scheduler) Create(ctx context.Context, by string, req Request, key string) (r *Recording, created bool, err error) {
	if len(key) > MaxKey {
		return nil, false, invalid("the idempotency key is longer than %d bytes", MaxKey)
	}
	// The same moment can be written in many ways.
	req.Start, req.End = req.Start.UTC(), req.End.UTC()
	if p := req.Programme; p != nil {
		req.Programme = &ProgrammeRef{p.Start.UTC(), p.Title}
	}
	b, err := json.Marshal(req)
	if err != nil {
		return nil, false, invalid("a time is out of range")
	}
	print := sha256.Sum256(b)
	err = s.tx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		if key != "" {
			if r, err = known(ctx, tx, by, key, print[:], now); err != nil {
				return err
			}
			if r != nil {
				s.view(r, by)
				return nil
			}
		}
		if r, created, err = s.enter(ctx, tx, by, req, now); err != nil {
			return err
		}
		if key != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO idempotency_keys (person_id, key, fingerprint, recording_id, created_at) VALUES (?, ?, ?, ?, ?)`,
				by, key, print[:], r.ID, store.Time(now)); err != nil {
				return err
			}
		}
		r, err = s.loadFor(ctx, tx, now, by, r.ID)
		return err
	})
	if err != nil {
		return nil, false, s.discreet(err, by)
	}
	if created {
		s.Log.Info("a recording is booked", "recording", r.ID, "start", r.EffectiveStart, "end", r.EffectiveEnd)
	}
	s.poke()
	return s.observe(r), created, nil
}

// enter books a recording by hand, or joins somebody to the one that is the
// same.
func (s *Scheduler) enter(ctx context.Context, tx *sql.Tx, by string, req Request, now time.Time) (r *Recording, created bool, err error) {
	if r, err = s.book(ctx, tx, by, req, now); err != nil {
		return nil, false, err
	}
	open, err := findOpen(ctx, tx, now)
	if err != nil {
		return nil, false, err
	}
	o, err := s.same(ctx, open, r)
	if err != nil {
		return nil, false, err
	}
	if o != nil {
		if err := s.join(ctx, tx, open, o, r, now); err != nil {
			return nil, false, err
		}
		r = o
	} else {
		if err := s.giveWay(ctx, tx, open, nil, r, now); err != nil {
			return nil, false, err
		}
		if err := s.add(ctx, tx, open, r, req, now); err != nil {
			return nil, false, err
		}
	}
	return r, o == nil, want(ctx, tx, r.ID, by, true)
}

// add stores a new recording, if there's room for it.
func (s *Scheduler) add(ctx context.Context, tx *sql.Tx, open []*Recording, r *Recording, req Request, now time.Time) error {
	if scheduled(open) >= MaxScheduled {
		return ErrTooMany
	}
	before := s.unplaced(open, now)
	open = append(open, r)
	// The row has to be there for its events.
	if err := insert(ctx, tx, r); err != nil {
		return err
	}
	detail := map[string]any{"start": r.Start, "end": r.End}
	if req.Now && r.Programme == nil && req.End.IsZero() && req.Duration == 0 {
		detail["no_guide"] = true
	}
	if err := addEvent(ctx, tx, r.ID, now, EventScheduled, detail); err != nil {
		return err
	}
	if late := now.Sub(r.Start); late >= time.Second && !req.Now {
		if err := addEvent(ctx, tx, r.ID, now, EventLateStart, map[string]any{"seconds": int(late.Seconds())}); err != nil {
			return err
		}
	}
	return s.place(ctx, tx, open, before, r, now)
}

// scheduled is how many recordings haven't begun.
func scheduled(open []*Recording) (n int) {
	for _, o := range open {
		if o.planned() {
			n++
		}
	}
	return n
}

// now is the time for what is written, as it's read later. So a booking's
// answer has the same times as every later one.
func (s *Scheduler) now() time.Time { return store.Round(s.Clock.Now()) }

// known returns the recording that somebody booked with key, or nil.
func known(ctx context.Context, tx *sql.Tx, by, key string, print []byte, now time.Time) (*Recording, error) {
	if _, err := tx.ExecContext(ctx, `DELETE FROM idempotency_keys WHERE created_at < ?`, store.Time(now.Add(-keepKeys))); err != nil {
		return nil, err
	}
	var before []byte
	var id sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT fingerprint, recording_id FROM idempotency_keys WHERE person_id = ? AND key = ?`, by, key).Scan(&before, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(before, print) || !id.Valid {
		return nil, ErrKeyReused
	}
	r, err := load(ctx, tx, now, id.String)
	if err == nil && (r.State == StateDeleting || !r.wantedBy(by)) {
		return nil, ErrKeyReused
	}
	return r, err
}

// book makes a recording from a request. The channel has to be in one of the
// person's playlists.
func (s *Scheduler) book(ctx context.Context, tx *sql.Tx, by string, req Request, now time.Time) (*Recording, error) {
	cfg := s.Config().Recording
	r := &Recording{ID: uuid.Must(uuid.NewV7()).String(), ChannelID: req.ChannelID, State: StateScheduled, ByHand: true,
		AskedAt: now, CreatedAt: now, UpdatedAt: now,
		PaddingBefore: cfg.PaddingBefore.Duration, PaddingAfter: cfg.PaddingAfter.Duration}
	var gone bool
	err := tx.QueryRowContext(ctx, `SELECT c.name, c.gone_at IS NOT NULL, c.playlist_id, `+sourceColumns+`
		FROM channels c WHERE `+library.Has+` AND c.id = ?`, by, req.ChannelID).Scan(&r.ChannelName, &gone, &r.playlist, &r.source, &r.limit)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoChannel
	}
	if err != nil {
		return nil, err
	}
	if gone {
		return nil, invalid("the playlist doesn't list this channel any more")
	}

	ways := 0
	for _, way := range []bool{req.Programme != nil, req.Now, !req.Start.IsZero()} {
		if way {
			ways++
		}
	}
	if ways != 1 {
		return nil, invalid("say what to record with one of programme, start_at and now")
	}
	if req.Duration != 0 && !req.Now {
		return nil, invalid("duration_seconds goes with now")
	}
	var p *library.Programme // to take the title and the details from
	follow := false
	switch {
	case req.Programme != nil:
		if !req.End.IsZero() {
			return nil, invalid("end_at doesn't go with a programme")
		}
		found, err := s.Library.Programme(ctx, req.ChannelID, req.Programme.Start, req.Programme.Title)
		if errors.Is(err, library.ErrNotFound) {
			return nil, ErrNoProgramme
		}
		if err != nil {
			return nil, err
		}
		p = &found
		r.Origin, r.Start, r.End, follow = FromProgramme, p.Start, p.End, true
	case req.Now:
		onAir, err := s.Library.OnAir(ctx, req.ChannelID, now)
		if err == nil {
			p = &onAir
		} else if !errors.Is(err, library.ErrNotFound) {
			return nil, err
		}
		r.Origin, r.Start = Now, now
		switch {
		case !req.End.IsZero() && req.Duration != 0:
			return nil, invalid("end_at and duration_seconds exclude each other")
		case req.Duration != 0:
			if req.Duration < minNow {
				return nil, invalid("duration_seconds must be at least %d", int(minNow.Seconds()))
			}
			r.End, r.PaddingAfter = now.Add(req.Duration), 0
		case !req.End.IsZero():
			r.End, r.PaddingAfter = req.End, 0
		case p != nil:
			r.End, follow = earlier(p.End, now.Add(cfg.MaxDuration.Duration)), true
		default:
			r.End, r.PaddingAfter = now.Add(cfg.NowWithoutGuide.Duration), 0
		}
		r.PaddingBefore = 0
		if req.PaddingBefore != nil {
			return nil, invalid("padding_before_seconds doesn't go with now")
		}
	default:
		if req.End.IsZero() {
			return nil, invalid("start_at needs an end_at")
		}
		r.Origin, r.Start, r.End = Manual, req.Start, req.End
	}
	if p != nil {
		r.Programme = programmeOf(p)
		r.Title = p.Title
	}
	if req.FollowGuide != nil {
		if *req.FollowGuide && !follow {
			return nil, invalid("follow_guide needs a programme, and no end of its own")
		}
		follow = *req.FollowGuide
	}
	if follow {
		r.FollowGuide, r.GuideStart = true, p.Start
		r.Told = s.told(ctx, p)
	}
	r.Title = cmp.Or(req.Title, tidy(r.Title), tidy(r.ChannelName), "?")
	if req.PaddingBefore != nil {
		r.PaddingBefore = *req.PaddingBefore
	}
	if req.PaddingAfter != nil {
		r.PaddingAfter = *req.PaddingAfter
	}
	if err := s.check(r, now); err != nil {
		return nil, err
	}
	r.EffectiveStart, r.EffectiveEnd = r.wants()
	return r, nil
}

// programmeOf is what a recording keeps of a guide's entry.
func programmeOf(p *library.Programme) *Programme {
	return &Programme{finalize.Programme{Title: p.Title, Subtitle: p.Subtitle, Description: p.Description, Episode: p.Episode, Start: p.Start, End: p.End}, p.Category, p.Image}
}

// told is what tells a programme apart from those around it.
func (s *Scheduler) told(ctx context.Context, p *library.Programme) told {
	around, err := s.around(ctx, p.ChannelID, p.Start)
	if err != nil {
		s.Log.Error("the guide can't be read around a programme", "channel", p.ChannelID, "start", p.Start, "err", err)
	}
	return remember(around, p)
}

// tidy makes a title out of what a guide or a playlist has, which can be
// anything.
func tidy(s string) string {
	s = strings.Join(strings.FieldsFunc(strings.ToValidUTF8(s, ""), func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if r := []rune(s); len(r) > MaxTitle {
		s = strings.TrimSpace(string(r[:MaxTitle-1])) + "…"
	}
	return s
}

// check validates what a client can set.
func (s *Scheduler) check(r *Recording, now time.Time) (err error) {
	r.Start, r.End = store.Round(r.Start), store.Round(r.End)
	r.Title = strings.TrimSpace(r.Title)
	most := s.Config().Recording.MaxDuration.Duration
	if err := checkTitle(r.Title); err != nil {
		return err
	}
	switch {
	case !r.End.After(r.Start):
		return invalid("the end must be after the start")
	case r.Origin == Manual && r.End.Sub(r.Start) < minNow:
		// The next one on the same connection may take half a minute of it.
		return invalid("a recording must be at least %d seconds long", int(minNow.Seconds()))
	case !r.End.After(now):
		return invalid("the end must be in the future")
	case r.End.Sub(r.Start) > most:
		return invalid("a recording can be at most %v long", most)
	case r.End.Year() > 9000:
		return invalid("the end is too far away")
	}
	return checkPadding(r.PaddingBefore, r.PaddingAfter)
}

func checkTitle(title string) error {
	switch {
	case title == "" || utf8.RuneCountInString(title) > MaxTitle:
		return invalid("title must have 1 to %d characters", MaxTitle)
	case !utf8.ValidString(title) || strings.ContainsFunc(title, unicode.IsControl):
		return invalid("title has control characters")
	}
	return nil
}

func checkPadding(paddings ...time.Duration) error {
	for _, p := range paddings {
		if p < 0 || p > MaxPadding || p%time.Second != 0 {
			return invalid("padding must be 0 to %d seconds", int(MaxPadding.Seconds()))
		}
	}
	return nil
}

// unplaced are the recordings that have no room as it is.
func (s *Scheduler) unplaced(open []*Recording, now time.Time) map[string][]*Recording {
	copies := make([]*Recording, len(open))
	for i, r := range open {
		c := *r
		copies[i] = &c
	}
	return plan(copies, s.Config().Recording.MaxConcurrent, now)
}

// place works out the windows with r in them, new or changed, and stores
// them. If r, or another one that had room before, has none, it's a
// ConflictError.
func (s *Scheduler) place(ctx context.Context, tx *sql.Tx, open []*Recording, before map[string][]*Recording, r *Recording, now time.Time) error {
	all, err := s.replan(ctx, tx, open, now)
	if err != nil {
		return err
	}
	if err := conflict(open, before, all, r); err != nil {
		return err
	}
	return s.saveAll(ctx, tx, open, now)
}

// conflict is the ConflictError if more recordings have no room than before,
// r or others, or nil.
func conflict(open []*Recording, before, blocked map[string][]*Recording, r *Recording) error {
	inTheWay := map[string]*Recording{}
	for _, o := range open {
		others, is := blocked[o.ID]
		if _, was := before[o.ID]; !is || was {
			continue
		}
		inTheWay[o.ID] = o
		for _, o := range others {
			inTheWay[o.ID] = o
		}
	}
	delete(inTheWay, r.ID)
	if len(inTheWay) > 0 {
		return &ConflictError{Recordings: slices.SortedFunc(maps.Values(inTheWay), byStart)}
	}
	return nil
}

// Change is what a client can change. Nil fields stay.
type Change struct {
	Title                       *string
	Start, End                  *time.Time
	PaddingBefore, PaddingAfter *time.Duration
}

// Update changes a recording: anything while it's scheduled, only to a later
// end while it's running.
func (s *Scheduler) Update(ctx context.Context, by, id string, c Change) (r *Recording, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		open, err := findOpen(ctx, tx, now)
		if err != nil {
			return err
		}
		if r = recordingOf(open, id); r == nil {
			if r, err = s.loadFor(ctx, tx, now, by, id); err != nil {
				return err
			}
			return fmt.Errorf("%w: the recording is over", ErrState)
		}
		if !s.view(r, by) {
			return ErrNotFound
		}
		before := s.unplaced(open, now)
		was := *r
		switch {
		case r.allows(ActionEdit):
			if c.Title != nil {
				r.Title = *c.Title
			}
			if c.Start != nil && !c.Start.Equal(r.Start) || c.End != nil && !c.End.Equal(r.End) {
				r.FollowGuide = false // the user knows better
			}
			if c.Start != nil {
				r.Start = *c.Start
			}
			if c.End != nil {
				r.End = *c.End
			}
			if c.PaddingBefore != nil {
				r.PaddingBefore = *c.PaddingBefore
			}
			if c.PaddingAfter != nil {
				r.PaddingAfter = *c.PaddingAfter
			}
		case r.allows(ActionExtend):
			if c.Title != nil || c.Start != nil || c.PaddingBefore != nil || c.PaddingAfter != nil {
				return fmt.Errorf("%w: only end_at can be changed while it's recording", ErrState)
			}
			if c.End != nil {
				if c.End.Before(r.End) {
					return fmt.Errorf("%w: the end can only be moved to later while it's recording; stop it instead", ErrState)
				}
				r.End = *c.End
			}
		case r.shared && r.planned():
			return errShared
		default:
			return fmt.Errorf("%w: the recording is over", ErrState)
		}
		if slices.Equal(r.values(), r.stored) {
			return nil
		}
		if err := s.check(r, now); err != nil {
			return err
		}
		if !r.Start.Equal(was.Start) || !r.End.Equal(was.End) || r.PaddingBefore != was.PaddingBefore || r.PaddingAfter != was.PaddingAfter {
			delete(before, r.ID)
			r.AskedAt, r.ByHand = now, true
			if _, err := tx.ExecContext(ctx, `UPDATE recording_people SET by_hand = 1 WHERE recording_id = ?`, id); err != nil {
				return err
			}
			others := slices.DeleteFunc(slices.Clone(open), func(o *Recording) bool { return o == r })
			if err := s.giveWay(ctx, tx, others, before, r, now); err != nil {
				return err
			}
			if err := addEvent(ctx, tx, r.ID, now, EventChanged, map[string]any{"start": r.Start, "end": r.End}); err != nil {
				return err
			}
		}
		return s.place(ctx, tx, open, before, r, now)
	})
	if err != nil {
		return nil, s.discreet(err, by)
	}
	s.poke()
	return s.observe(r), nil
}

// Cancel calls off a recording, or stops it if it's running: what is there
// stays, as a partial recording. If it's ending already, nothing changes.
func (s *Scheduler) Cancel(ctx context.Context, by, id string) (r *Recording, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		if r, err = s.loadFor(ctx, tx, now, by, id); err != nil {
			return err
		}
		switch {
		case r.shared && r.claims():
			return errShared
		case r.planned():
			return callOff(ctx, tx, r, now)
		case r.State == StateRecording:
			r.StoppedAt = now
			return r.take(ctx, tx, now, move{step: stepStop})
		case r.State != StateDeleting && (r.Status() == StatusFinalizing || r.Outcome == Cancelled || !r.StoppedAt.IsZero()):
			return nil // it's what the caller wants, or as good
		default:
			return fmt.Errorf("%w: the recording is over", ErrState)
		}
	})
	if err != nil {
		return nil, err
	}
	s.poke()
	return s.observe(r), nil
}

// callOff ends a recording that the user didn't want, before there were media.
func callOff(ctx context.Context, tx *sql.Tx, r *Recording, now time.Time) error {
	return r.take(ctx, tx, now, move{step: stepCancel})
}

// Delete removes a recording and its files. If the files can't be deleted for
// now, it returns the recording as it is left: it's tried again until they
// are. If everybody has their own recordings and others want this one, too,
// it's only taken from this person.
func (s *Scheduler) Delete(ctx context.Context, by, id string) (left *Recording, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		if left, err = s.loadFor(ctx, tx, now, by, id); err != nil || left.State == StateDeleting {
			return err
		}
		if left.shared {
			left = nil
			return leave(ctx, tx, id, by)
		}
		err := left.take(ctx, tx, now, move{step: stepDelete})
		if errors.Is(err, ErrState) {
			return fmt.Errorf("%w: stop the recording first", ErrState)
		}
		return err
	})
	if err != nil || left == nil {
		return nil, err
	}
	s.mu.Lock()
	j := s.erase(left, eraseEvery)
	s.mu.Unlock()
	s.poke() // there's room for others
	select {
	case <-j.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if j.err != nil {
		return left, nil
	}
	return nil, nil
}

// Get returns a recording with its events, oldest first.
func (s *Scheduler) Get(ctx context.Context, by, id string) (*Recording, []Event, error) {
	r, err := s.loadFor(ctx, s.DB, s.now(), by, id)
	if err != nil {
		return nil, nil, err
	}
	s.observe(r)
	rows, err := s.DB.QueryContext(ctx, `SELECT at, kind, detail FROM recording_events WHERE recording_id = ? ORDER BY id`, id)
	events, err := store.Collect(rows, err, func(row store.Scanner) (e Event, err error) {
		err = row.Scan(moment{&e.At}, &e.Kind, parsed{&e.Detail})
		return e, err
	})
	if err == nil && s.separate(by) {
		err = s.hush(ctx, events, by)
	}
	return r, events, err
}

// Filter narrows a List.
type Filter struct {
	Statuses []Status // any of these; none: all
	Channel  string
	Mine     bool // only this person's
}

// List returns up to limit of the recordings that somebody may see, after the
// id after, in the order they were booked.
func (s *Scheduler) List(ctx context.Context, by string, f Filter, after string, limit int) ([]*Recording, error) {
	now := s.now()
	where, args := `WHERE r.id > ?`, []any{after}
	if f.Channel != "" {
		where += ` AND r.channel_id = ?`
		args = append(args, f.Channel)
	}
	if f.Mine || s.separate(by) {
		where += ` AND EXISTS (SELECT 1 FROM recording_people WHERE recording_id = r.id AND person_id = ?)`
		args = append(args, by)
	}
	if len(f.Statuses) > 0 {
		open := true
		args = append(args, store.Time(now))
		for _, status := range f.Statuses {
			args = append(args, string(status))
			open = open && slices.Contains(slices.Collect(maps.Values(statusOf)), status)
		}
		where += ` AND ` + listedStatus + ` IN (?` + strings.Repeat(`, ?`, len(f.Statuses)-1) + `)`
		if open {
			where += ` AND r.state <> 'done'` // which they aren't, and there's an index
		}
	}
	rs, err := find(ctx, s.DB, now, where+` ORDER BY r.id LIMIT ?`, append(args, limit)...)
	for _, r := range rs {
		s.view(r, by)
		s.observe(r)
	}
	return rs, err
}
