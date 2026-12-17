package scheduler

import (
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

	"fibre-recorder/internal/finalize"
	"fibre-recorder/internal/library"
	"fibre-recorder/internal/store"

	"github.com/google/uuid"
)

// Limits on what clients send.
const (
	MaxTitle     = 200
	MaxPadding   = 2 * time.Hour
	MaxKey       = 200
	MaxScheduled = 1000
	minNow       = time.Minute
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
	if !utf8.ValidString(key) {
		return nil, false, invalid("the idempotency key isn't UTF-8")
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
	var id string
	err = s.write(ctx, by, func(u *unit) error {
		created = false
		if key != "" {
			if id, err = s.known(u, by, key, print[:]); err != nil || id != "" {
				return err
			}
		}
		r, err := s.book(u, by, req)
		if err != nil {
			return err
		}
		open, err := u.all()
		if err != nil {
			return err
		}
		o, err := s.same(u.ctx, open, r)
		if err != nil {
			return err
		}
		if o != nil {
			id = o.ID
			if err := s.join(u, open, o, r); err != nil {
				return err
			}
			if o.wantedBy(by) && key == "" {
				return nil
			}
			return u.emit(o, wanted{By: by, Key: key, Fingerprint: fingerprint(key, print[:])})
		}
		id, created = r.ID, true
		return s.add(u, open, r, req, key, print[:])
	})
	if err != nil {
		return nil, false, s.discreet(ctx, err, by)
	}
	s.poke() // it's written; what is due runs now, whatever the answer
	if r, err = s.loadFor(ctx, s.now(), by, id); err != nil {
		return nil, false, err
	}
	if created {
		s.Log.Info("a recording is booked", "recording", r.ID, "start", r.EffectiveStart, "end", r.EffectiveEnd)
	}
	return s.observe(r), created, nil
}

// fingerprint is what is kept of a request with a key.
func fingerprint(key string, print []byte) []byte {
	if key == "" {
		return nil
	}
	return print
}

// add books a new recording, if there's room for it.
func (s *Scheduler) add(u *unit, open []*Recording, r *Recording, req Request, key string, print []byte) error {
	scheduled := 0
	for _, o := range open {
		if o.planned() {
			scheduled++
		}
	}
	if scheduled >= MaxScheduled {
		return ErrTooMany
	}
	before := s.unplaced(open, u.now)
	u.add(r, booked{By: u.by, Origin: r.Origin, Title: r.Title, ChannelID: r.ChannelID, ChannelName: r.ChannelName,
		Programme: r.Programme, FollowGuide: r.FollowGuide, GuideStart: r.GuideStart, Start: r.Start, End: r.End,
		PaddingBefore: r.PaddingBefore, PaddingAfter: r.PaddingAfter, Effective: window{r.EffectiveStart, r.EffectiveEnd},
		NoGuide: req.Now && r.Programme == nil && req.End.IsZero() && req.Duration == 0, Key: key, Fingerprint: fingerprint(key, print)})
	if late := u.now.Sub(r.Start); late >= time.Second && !req.Now {
		if err := u.emit(r, lateStart{int(late.Seconds())}); err != nil {
			return err
		}
	}
	return s.place(u, append(open, r), before, r)
}

// now is the time for what is written, as it's read later. So a booking's
// answer has the same times as every later one.
func (s *Scheduler) now() time.Time { return store.Round(s.Clock.Now()) }

// known returns the recording that somebody booked with key, or "".
func (s *Scheduler) known(u *unit, by, key string, print []byte) (string, error) {
	id, err := s.proj.known(by, key, print, u.now)
	if err != nil || id == "" {
		return "", err
	}
	r, err := u.get(id)
	if err != nil || r.State == StateDeleting || !r.wantedBy(by) {
		return "", ErrKeyReused
	}
	return id, nil
}

// book makes a recording from a request. The channel has to be in one of the
// person's playlists.
func (s *Scheduler) book(u *unit, by string, req Request) (*Recording, error) {
	ctx, now := u.ctx, u.now
	cfg := s.Config().Recording
	r := &Recording{ID: uuid.Must(uuid.NewV7()).String(), ChannelID: req.ChannelID, State: StateScheduled, AskedAt: now,
		PaddingBefore: cfg.PaddingBefore.Duration, PaddingAfter: cfg.PaddingAfter.Duration}
	var gone bool
	err := s.DB.QueryRowContext(ctx, `SELECT c.name, c.gone_at IS NOT NULL, c.playlist_id, `+sourceColumns+`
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
		found, err := s.Library.Showings(ctx, req.ChannelID, req.Programme.Title, req.Programme.Start, req.Programme.Start)
		if err != nil {
			return nil, err
		}
		if len(found) == 0 {
			return nil, ErrNoProgramme
		}
		p = &found[0]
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
		r.Programme = &Programme{finalize.Programme{Title: p.Title, Subtitle: p.Subtitle, Description: p.Description, Episode: p.Episode, Start: p.Start, End: p.End}, p.Category, p.Image}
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
	switch {
	case r.Title == "" || utf8.RuneCountInString(r.Title) > MaxTitle:
		return invalid("title must have 1 to %d characters", MaxTitle)
	case !utf8.ValidString(r.Title) || strings.ContainsFunc(r.Title, unicode.IsControl):
		return invalid("title has control characters")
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
	for _, p := range []time.Duration{r.PaddingBefore, r.PaddingAfter} {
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
		copies[i] = r.clone()
	}
	return plan(copies, s.Config().Recording.MaxConcurrent, now)
}

// place works out the windows with r in them, new or changed. If r, or
// another one that had room before, has none, it's a ConflictError.
func (s *Scheduler) place(u *unit, open []*Recording, before map[string][]*Recording, r *Recording) error {
	all, err := s.replan(u, open)
	if err != nil {
		return err
	}
	inTheWay := map[string]*Recording{}
	for _, o := range open {
		others, is := all[o.ID]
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
	err = s.write(ctx, by, func(u *unit) error {
		open, err := u.all()
		if err != nil {
			return err
		}
		i := slices.IndexFunc(open, func(o *Recording) bool { return o.ID == id })
		if i < 0 {
			if _, err := s.loadFor(ctx, u.now, by, id); err != nil {
				return err
			}
			return fmt.Errorf("%w: the recording is over", ErrState)
		}
		r := open[i]
		if !s.view(r, by) {
			return ErrNotFound
		}
		next := r.clone()
		switch {
		case r.allows(ActionEdit):
			if c.Title != nil {
				next.Title = *c.Title
			}
			if c.Start != nil && !c.Start.Equal(r.Start) || c.End != nil && !c.End.Equal(r.End) {
				next.FollowGuide = false // the user knows better
			}
			if c.Start != nil {
				next.Start = *c.Start
			}
			if c.End != nil {
				next.End = *c.End
			}
			if c.PaddingBefore != nil {
				next.PaddingBefore = *c.PaddingBefore
			}
			if c.PaddingAfter != nil {
				next.PaddingAfter = *c.PaddingAfter
			}
		case r.allows(ActionExtend):
			if c.Title != nil || c.Start != nil || c.PaddingBefore != nil || c.PaddingAfter != nil {
				return fmt.Errorf("%w: only end_at can be changed while it's recording", ErrState)
			}
			if c.End != nil {
				if c.End.Before(r.End) {
					return fmt.Errorf("%w: the end can only be moved to later while it's recording; stop it instead", ErrState)
				}
				next.End = *c.End
			}
		case r.shared && r.planned():
			return errShared
		default:
			return fmt.Errorf("%w: the recording is over", ErrState)
		}
		same := next.Start.Equal(r.Start) && next.End.Equal(r.End) && next.PaddingBefore == r.PaddingBefore && next.PaddingAfter == r.PaddingAfter
		if same && next.Title == r.Title {
			return nil
		}
		if err := s.check(next, u.now); err != nil {
			return err
		}
		before := s.unplaced(open, u.now)
		if next.Title != r.Title {
			if err := u.emit(r, renamed{next.Title}); err != nil {
				return err
			}
		}
		if same {
			return nil
		}
		delete(before, r.ID)
		if err := u.emit(r, changed{Start: next.Start, End: next.End, PaddingBefore: next.PaddingBefore, PaddingAfter: next.PaddingAfter,
			FollowGuide: next.FollowGuide, Asked: true}); err != nil {
			return err
		}
		return s.place(u, open, before, r)
	})
	if err != nil {
		return nil, s.discreet(ctx, err, by)
	}
	s.poke()
	if r, err = s.loadFor(ctx, s.now(), by, id); err != nil {
		return nil, err
	}
	return s.observe(r), nil
}

// Cancel calls off a recording, or stops it if it's running: what is there
// stays, as a partial recording. If it's ending already, nothing changes.
func (s *Scheduler) Cancel(ctx context.Context, by, id string) (r *Recording, err error) {
	err = s.write(ctx, by, func(u *unit) error {
		r, err := s.mine(u, by, id)
		if err != nil {
			return err
		}
		switch {
		case r.shared && r.claims():
			return errShared
		case r.planned():
			return u.emit(r, cancelled{})
		case r.State == StateRecording:
			return u.emit(r, stopped{})
		case r.State != StateDeleting && (r.Status() == StatusFinalizing || r.Outcome == Cancelled || !r.StoppedAt.IsZero()):
			return nil // it's what the caller wants, or as good
		}
		return fmt.Errorf("%w: the recording is over", ErrState)
	})
	if err != nil {
		return nil, err
	}
	s.poke()
	if r, err = s.loadFor(ctx, s.now(), by, id); err != nil {
		return nil, err
	}
	return s.observe(r), nil
}

// mine returns a recording to decide on, if it's somebody's business.
func (s *Scheduler) mine(u *unit, by, id string) (*Recording, error) {
	r, err := u.get(id)
	if err != nil {
		return nil, err
	}
	if !s.view(r, by) {
		return nil, ErrNotFound
	}
	return r, nil
}

// Delete removes a recording and its files. If the files can't be deleted for
// now, it returns the recording as it is left: it's tried again until they
// are. If everybody has their own recordings and others want this one, too,
// it's only taken from this person.
func (s *Scheduler) Delete(ctx context.Context, by, id string) (left *Recording, err error) {
	gone := false
	err = s.write(ctx, by, func(u *unit) error {
		r, err := s.mine(u, by, id)
		switch {
		case err != nil || r.State == StateDeleting:
			return err
		case r.shared:
			gone = true
			return u.emit(r, unwanted{by})
		case !r.can(stepDelete):
			return fmt.Errorf("%w: stop the recording first", ErrState)
		}
		return u.emit(r, deleting{})
	})
	if err != nil || gone {
		return nil, err
	}
	// It's written: its files go, also if the caller has gone.
	if left, err = s.loadFor(context.WithoutCancel(ctx), s.now(), by, id); err != nil {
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
	r, err := s.loadFor(ctx, s.now(), by, id)
	if err != nil {
		return nil, nil, err
	}
	s.observe(r)
	events := s.proj.events(id)
	if s.separate(by) {
		err = s.hush(events, by)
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
	mine := f.Mine || s.separate(by)
	if f.Channel != "" { // its playlist may be gone, and the recordings have no channel any more
		var exists bool
		if err := s.DB.QueryRowContext(ctx, `SELECT count(*) > 0 FROM channels WHERE id = ?`, f.Channel).Scan(&exists); err != nil || !exists {
			return nil, err
		}
	}
	page := s.proj.list(func(r *Recording) bool {
		if r.ID <= after || f.Channel != "" && r.ChannelID != f.Channel || mine && !r.wantedBy(by) {
			return false
		}
		seen := *r // lapse only for the status
		seen.lapse(now)
		return len(f.Statuses) == 0 || slices.Contains(f.Statuses, seen.Status())
	}, limit)
	for _, r := range page {
		r.lapse(now)
	}
	if err := s.enrich(ctx, page, true); err != nil {
		return nil, err
	}
	for _, r := range page {
		s.view(r, by)
		s.observe(r)
	}
	return page, nil
}
