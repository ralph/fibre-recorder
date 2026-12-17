// Package library keeps playlists, their channels and the guide, and
// refreshes them (spec §3, §4, decisions 2 and 25).
package library

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"fibre-recorder/internal/auth"
	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/config"
	"fibre-recorder/internal/egress"
	"fibre-recorder/internal/store"
	"fibre-recorder/internal/weburl"

	"github.com/google/uuid"
)

// Limits on what clients send.
const (
	MaxPlaylists       = 100
	MaxName            = 100
	MaxClientRef       = 200
	MaxURL             = 4096
	MaxConnectionLimit = 32
)

var (
	ErrNotFound     = errors.New("not found")
	ErrTooMany      = fmt.Errorf("at most %d playlists", MaxPlaylists)
	ErrInvalidInput = errors.New("invalid input") // wrapped with the field's problem
)

// Fetcher is what the library fetches with: *egress.Client.
type Fetcher interface {
	Fetch(ctx context.Context, req egress.Request) (*egress.Response, error)
}

// Library is the playlists, channels and guide in the database.
type Library struct {
	db    *sql.DB
	clk   clock.Clock
	fetch Fetcher
	cfg   func() *config.Config
	log   *slog.Logger
	wake  chan struct{}
	// refreshMu runs one refresh at a time: Run is the only caller in the
	// server, but RefreshPlaylist and RefreshGuide are exported.
	refreshMu sync.Mutex

	guides atomic.Uint64 // see GuideChanges

	// Recordings tells which recordings need a playlist's channels. Without
	// it, none do.
	Recordings Recordings
}

// Recordings is the scheduler, for Delete.
type Recordings interface {
	// Hold runs f while nobody can book. claims returns the recordings that
	// are scheduled or record on a playlist's channels.
	Hold(ctx context.Context, f func(claims func(playlist string) ([]Claim, error)) error) error
}

// Claim is a recording that needs a channel, and whose it is.
type Claim struct {
	ID     string
	People []string
}

// New returns a Library. cfg gives the live settings (refresh intervals).
func New(db *sql.DB, clk clock.Clock, fetch Fetcher, cfg func() *config.Config, log *slog.Logger) *Library {
	return &Library{db: db, clk: clk, fetch: fetch, cfg: cfg, log: log, wake: make(chan struct{}, 1)}
}

// Playlist is a playlist as the API shows it, minus the redaction.
type Playlist struct {
	ID              string
	Name            string
	ClientRef       string
	URL             string // secret
	GuideURL        string // secret: set by the client
	M3UGuideURL     string // secret: from the playlist's header
	ConnectionLimit int    // 0: no limit
	CreatedAt       time.Time
	UpdatedAt       time.Time
	Playlist, Guide RefreshState
	Channels        int // not gone
}

// EffectiveGuideURL is the guide the library fetches.
func (p Playlist) EffectiveGuideURL() string {
	if p.GuideURL != "" {
		return p.GuideURL
	}
	return p.M3UGuideURL
}

// RefreshState is how the last refresh of the playlist or its guide went.
type RefreshState struct {
	RefreshedAt time.Time // last success; zero if none yet
	NextAt      time.Time
	// Generation counts the requests that made it due (a new source, a
	// refresh request). A refresh publishes nothing if it moved meanwhile.
	Generation int
	Error      string // the last failure, redacted; empty after a success
	Failures   int    // in a row
}

// What Playlist.RefreshStates returns.
const (
	RefreshPending = "pending" // it's due, or it's going on
	RefreshOK      = "ok"
	RefreshFailed  = "failed"
	RefreshNone    = "none" // there's no guide
)

// RefreshStates are the states of the playlist's and its guide's refresh.
func (p Playlist) RefreshStates(now time.Time) (playlist, guide string) {
	playlist, guide = p.Playlist.state(now), p.Guide.state(now)
	if guide == RefreshOK && p.EffectiveGuideURL() == "" {
		guide = RefreshNone
	}
	return playlist, guide
}

func (r RefreshState) state(now time.Time) string {
	switch {
	case !r.NextAt.After(now): // as refreshDue sees it
		return RefreshPending
	case r.Error != "":
		return RefreshFailed
	}
	return RefreshOK
}

// Input is what a client sends to add or change a playlist. For a change,
// nil fields stay as they are; GuideURL and ConnectionLimit set to their
// zero value clear them.
type Input struct {
	Name            *string
	ClientRef       *string
	URL             *string
	GuideURL        *string
	ConnectionLimit *int
}

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidInput, fmt.Sprintf(format, a...))
}

// cleanText trims s and checks length and control characters.
func cleanText(field, s string, max int, required bool) (string, error) {
	s = strings.TrimSpace(s)
	n := utf8.RuneCountInString(s)
	switch {
	case required && n == 0:
		return "", invalid("%s is required", field)
	case n > max:
		return "", invalid("%s is longer than %d characters", field, max)
	case !utf8.ValidString(s) || strings.ContainsFunc(s, unicode.IsControl):
		return "", invalid("%s has control characters", field)
	}
	return s, nil
}

// checkURL accepts absolute http and https URLs, and leaves out a fragment,
// which no server ever gets to see: with or without, it's the same address.
// The message never quotes the URL: it is a secret.
func checkURL(field, s string, required bool) (string, error) {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "#")
	switch {
	case s == "" && required:
		return "", invalid("%s is required", field)
	case s == "":
		return "", nil
	case len(s) > MaxURL:
		return "", invalid("%s is longer than %d characters", field, MaxURL)
	case weburl.Abs(s, nil, MaxURL) == "":
		return "", invalid("%s must be an absolute http or https URL", field)
	}
	return s, nil
}

// column is one checked playlist field and its value for SQL (nil for NULL).
type column struct {
	name string
	val  any
}

// normalize checks the fields in is set and returns them as columns: those
// that everybody who has the playlist has for themselves, and those that are
// the same for all. An empty client_ref, guide_url or a connection_limit of 0
// become NULL.
func normalize(in Input) (own, common []column, err error) {
	text := func(name string, v *string, max int, required bool) error {
		if v == nil {
			return nil
		}
		s, err := cleanText(name, *v, max, required)
		if required {
			own = append(own, column{name, s})
		} else {
			own = append(own, column{name, store.Null(s)})
		}
		return err
	}
	link := func(name string, v *string, required bool) error {
		if v == nil {
			return nil
		}
		s, err := checkURL(name, *v, required)
		if required {
			common = append(common, column{name, s})
		} else {
			common = append(common, column{name, store.Null(s)})
		}
		return err
	}
	if err := cmp.Or(
		text("name", in.Name, MaxName, true),
		text("client_ref", in.ClientRef, MaxClientRef, false),
		link("url", in.URL, true),
		link("guide_url", in.GuideURL, false),
	); err != nil {
		return nil, nil, err
	}
	if v := in.ConnectionLimit; v != nil {
		if *v < 0 || *v > MaxConnectionLimit {
			return nil, nil, invalid("connection_limit must be 1 to %d, or 0 for none", MaxConnectionLimit)
		}
		var limit any
		if *v > 0 {
			limit = *v
		}
		common = append(common, column{"connection_limit", limit})
	}
	return own, common, nil
}

const playlistColumns = `p.id, l.name, coalesce(l.client_ref, ''), p.url, coalesce(p.guide_url, ''), coalesce(p.m3u_guide_url, ''),
	coalesce(p.connection_limit, 0), p.created_at, p.updated_at,
	coalesce(p.playlist_refreshed_at, ''), p.playlist_next_at, coalesce(p.playlist_error, ''), p.playlist_failures, p.playlist_generation,
	coalesce(p.guide_refreshed_at, ''), p.guide_next_at, coalesce(p.guide_error, ''), p.guide_failures, p.guide_generation,
	(SELECT count(*) FROM channels c WHERE c.playlist_id = p.id AND c.gone_at IS NULL)`

func scanPlaylist(row store.Scanner) (Playlist, error) {
	var p Playlist
	var created, updated, pRef, pNext, gRef, gNext string
	if err := row.Scan(&p.ID, &p.Name, &p.ClientRef, &p.URL, &p.GuideURL, &p.M3UGuideURL, &p.ConnectionLimit,
		&created, &updated, &pRef, &pNext, &p.Playlist.Error, &p.Playlist.Failures, &p.Playlist.Generation,
		&gRef, &gNext, &p.Guide.Error, &p.Guide.Failures, &p.Guide.Generation, &p.Channels); err != nil {
		return Playlist{}, err
	}
	var err error
	for _, f := range []struct {
		s string
		t *time.Time
	}{{created, &p.CreatedAt}, {updated, &p.UpdatedAt}, {pRef, &p.Playlist.RefreshedAt}, {pNext, &p.Playlist.NextAt}, {gRef, &p.Guide.RefreshedAt}, {gNext, &p.Guide.NextAt}} {
		if *f.t, err = optTime(f.s); err != nil {
			return Playlist{}, err
		}
	}
	return p, nil
}

// fromPlaylists are the playlists somebody has (?1), each with what they
// call it; the admin has all, and calls them what the others do.
const fromPlaylists = ` FROM playlists p JOIN playlist_people l ON l.playlist_id = p.id AND l.person_id = (SELECT person_id FROM playlist_people
	WHERE playlist_id = p.id AND (person_id = ?1 OR ?1 = '` + auth.Admin + `') ORDER BY person_id <> ?1, person_id LIMIT 1)`

// Has is the condition in SQL for somebody (?1) to have the channel c in one
// of their playlists.
const Has = `(?1 = '` + auth.Admin + `' OR EXISTS (SELECT 1 FROM playlist_people WHERE playlist_id = c.playlist_id AND person_id = ?1))`

// load returns a playlist for the library itself, whoever has it: without a
// name or a client_ref.
func (l *Library) load(ctx context.Context, id string) (Playlist, error) {
	return l.one(ctx, ` FROM playlists p, (SELECT '' AS name, NULL AS client_ref) l WHERE p.id = ?`, id)
}

// Get returns one of somebody's playlists.
func (l *Library) Get(ctx context.Context, by, id string) (Playlist, error) {
	return l.one(ctx, fromPlaylists+` WHERE p.id = ?`, by, id)
}

func (l *Library) one(ctx context.Context, from string, args ...any) (Playlist, error) {
	p, err := scanPlaylist(l.db.QueryRowContext(ctx, `SELECT `+playlistColumns+from, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return Playlist{}, ErrNotFound
	}
	return p, err
}

// List returns up to limit of somebody's playlists after the id after, in id
// order.
func (l *Library) List(ctx context.Context, by, after string, limit int) ([]Playlist, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT `+playlistColumns+fromPlaylists+` WHERE p.id > ? ORDER BY p.id LIMIT ?`, by, after, limit)
	return store.Collect(rows, err, scanPlaylist)
}

// Add gives somebody a playlist, and schedules its first refresh if it's new
// (created). It isn't if somebody else has added the address before: then
// both have that playlist.
//
// Nor is it if this person has one with the same client_ref. That gets
// replaced, fields left out included: a client syncing its playlists to
// several devices adds each once, with its whole current state. But what is
// the same as the last time doesn't undo what others have changed since.
func (l *Library) Add(ctx context.Context, by string, in Input) (p Playlist, created bool, err error) {
	if in.Name == nil || in.URL == nil {
		return Playlist{}, false, invalid("name and url are required")
	}
	in.ClientRef = cmp.Or(in.ClientRef, new(string))
	in.GuideURL = cmp.Or(in.GuideURL, new(string))
	in.ConnectionLimit = cmp.Or(in.ConnectionLimit, new(int))
	own, common, err := normalize(in)
	if err != nil {
		return Playlist{}, false, err
	}
	ref, url, guide, limit := value(own, "client_ref"), value(common, "url"), value(common, "guide_url"), value(common, "connection_limit")
	var id string
	err = l.tx(ctx, func(tx *sql.Tx) error {
		// find sets id, if there is one.
		find := func(query string, args ...any) error {
			err := tx.QueryRowContext(ctx, query, args...).Scan(&id)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if err := find(`SELECT playlist_id FROM playlist_people WHERE person_id = ? AND client_ref = ?`, by, ref); err != nil {
			return err
		}
		if id != "" {
			news, err := pick(ctx, tx, common, `SELECT url IS NOT ?, guide_url IS NOT ?, connection_limit IS NOT ? FROM playlist_people WHERE playlist_id = ? AND person_id = ?`,
				url, guide, limit, id, by)
			if err != nil {
				return err
			}
			return errors.Join(l.change(ctx, tx, id, news), noted(ctx, tx, id, by, slices.Concat(own, common)))
		}
		if err := find(`SELECT id FROM playlists p WHERE url = ? AND NOT EXISTS (SELECT 1 FROM playlist_people WHERE playlist_id = p.id AND person_id = ?) ORDER BY id LIMIT 1`,
			url, by); err != nil {
			return err
		}
		// They have it from now on, and that's what they have said about it.
		join := func() error {
			_, err := tx.ExecContext(ctx, `INSERT INTO playlist_people (playlist_id, person_id, name, client_ref, url, guide_url, connection_limit)
				VALUES (?, ?, ?, ?, ?, ?, ?)`, id, by, value(own, "name"), ref, url, guide, limit)
			return err
		}
		if id != "" {
			// It may say what the others haven't.
			news, err := pick(ctx, tx, common, `SELECT false, guide_url IS NULL, connection_limit IS NULL FROM playlists WHERE id = ?`, id)
			if err != nil {
				return err
			}
			return errors.Join(l.change(ctx, tx, id, news), join())
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM playlists`).Scan(&n); err != nil {
			return err
		}
		if n >= MaxPlaylists {
			return ErrTooMany
		}
		id, created = uuid.Must(uuid.NewV7()).String(), true
		now := store.Time(l.clk.Now())
		_, err := tx.ExecContext(ctx, `INSERT INTO playlists (id, url, guide_url, connection_limit, created_at, updated_at, playlist_next_at, guide_next_at)
			VALUES (?1, ?2, ?3, ?4, ?5, ?5, ?5, ?5)`, id, url, guide, limit, now)
		return errors.Join(err, join())
	})
	if err != nil {
		return Playlist{}, false, err
	}
	l.poke()
	p, err = l.Get(ctx, by, id)
	return p, created, err
}

// tx runs f in a transaction, which nobody else writes in between.
func (l *Library) tx(ctx context.Context, f func(tx *sql.Tx) error) error {
	tx, err := l.db.BeginTx(ctx, nil) // takes the write lock (_txlock=immediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// value is the column's, or nil.
func value(cols []column, name string) any {
	for _, c := range cols {
		if c.name == name {
			return c.val
		}
	}
	return nil
}

// pick returns those of the common columns that a query says yes to: for the
// url, the guide_url and the connection_limit.
func pick(ctx context.Context, tx *sql.Tx, common []column, query string, args ...any) ([]column, error) {
	var url, guide, limit bool
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&url, &guide, &limit); err != nil {
		return nil, err
	}
	yes := map[string]bool{"url": url, "guide_url": guide, "connection_limit": limit}
	return slices.DeleteFunc(slices.Clone(common), func(c column) bool { return !yes[c.name] }), nil
}

// noted stores what somebody has said about a playlist.
func noted(ctx context.Context, tx *sql.Tx, id, by string, cols []column) error {
	var sets []string
	var args []any
	for _, c := range cols {
		if c.name == "client_ref" && c.val == nil {
			continue // it's never removed
		}
		sets, args = append(sets, c.name+" = ?"), append(args, c.val)
	}
	if len(sets) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE playlist_people SET `+strings.Join(sets, ", ")+` WHERE playlist_id = ? AND person_id = ?`, append(args, id, by)...)
	if store.IsUnique(err) {
		return invalid("client_ref is used by another playlist")
	}
	return err
}

// change sets common columns. A new url makes the playlist (and so its guide)
// due now; a new guide_url makes the guide due now.
func (l *Library) change(ctx context.Context, tx *sql.Tx, id string, common []column) error {
	now := store.Time(l.clk.Now())
	// SET expressions all see the row as it was, so the CASEs compare
	// against the old URLs.
	sets := []string{"updated_at = ?"}
	args := []any{now}
	for _, c := range common {
		switch c.name {
		case "url":
			sets = append(sets, "playlist_next_at = CASE WHEN url = ? THEN playlist_next_at ELSE ? END",
				"playlist_generation = playlist_generation + (url IS NOT ?)")
			args = append(args, c.val, now, c.val)
		case "guide_url":
			sets = append(sets, "guide_next_at = CASE WHEN guide_url IS ? THEN guide_next_at ELSE ? END",
				"guide_generation = guide_generation + (guide_url IS NOT ?)")
			args = append(args, c.val, now, c.val)
		}
		sets = append(sets, c.name+" = ?")
		args = append(args, c.val)
	}
	_, err := tx.ExecContext(ctx, `UPDATE playlists SET `+strings.Join(sets, ", ")+` WHERE id = ?`, append(args, id)...)
	return err
}

// holder returns who has the playlist, if by may see it: by, or for the
// admin somebody else.
func holder(ctx context.Context, tx *sql.Tx, by, id string) (person string, err error) {
	err = tx.QueryRowContext(ctx, `SELECT l.person_id`+fromPlaylists+` WHERE p.id = ?`, by, id).Scan(&person)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return person, err
}

// Update changes the fields in sets: the name and the client_ref for this
// person, the others for everybody who has the playlist. The admin can also
// name somebody else's.
func (l *Library) Update(ctx context.Context, by, id string, in Input) (Playlist, error) {
	own, common, err := normalize(in)
	if err != nil {
		return Playlist{}, err
	}
	if len(own)+len(common) > 0 {
		err := l.tx(ctx, func(tx *sql.Tx) error {
			who, err := holder(ctx, tx, by, id)
			if err != nil {
				return err
			}
			said := slices.Concat(own, common)
			if who != by {
				if value(own, "client_ref") != nil {
					return invalid("client_ref is for whoever has the playlist to set")
				}
				said = own // the rest isn't what they have said
			}
			return errors.Join(noted(ctx, tx, id, who, said), l.change(ctx, tx, id, common))
		})
		if err != nil {
			return Playlist{}, err
		}
		l.poke()
	}
	return l.Get(ctx, by, id)
}

// InUseError is a playlist that can't be deleted, because these recordings
// still need its channels: those that the client may know of.
type InUseError struct{ Recordings []string }

func (e *InUseError) Error() string {
	return "recordings on this playlist's channels are scheduled or running"
}

// Delete takes a playlist from somebody. If nobody else has it, or the admin
// deletes it, it's gone with its channels and guide. Finished recordings
// stay.
func (l *Library) Delete(ctx context.Context, by, id string) error {
	del := func(claims func(playlist string) ([]Claim, error)) error {
		return l.tx(ctx, func(tx *sql.Tx) error {
			if _, err := holder(ctx, tx, by, id); err != nil {
				return err
			}
			others := false
			if by != auth.Admin {
				if err := tx.QueryRowContext(ctx, `SELECT count(*) > 0 FROM playlist_people WHERE playlist_id = ? AND person_id <> ?`, id, by).Scan(&others); err != nil {
					return err
				}
			}
			all, err := claims(id)
			if err != nil {
				return err
			}
			if used := inUse(all, by, others, l.cfg().Recording.Separate); used != nil {
				return &InUseError{slices.DeleteFunc(used, func(id string) bool { return id == "" })}
			}
			if others {
				_, err = tx.ExecContext(ctx, `DELETE FROM playlist_people WHERE playlist_id = ? AND person_id = ?`, id, by)
			} else {
				_, err = tx.ExecContext(ctx, `DELETE FROM playlists WHERE id = ?`, id)
			}
			return err
		})
	}
	if l.Recordings == nil {
		return del(func(string) ([]Claim, error) { return nil, nil })
	}
	return l.Recordings.Hold(ctx, del)
}

// inUse returns the recordings that keep somebody from deleting a playlist,
// "" for those that aren't for them to see, or nil. Those of others can go
// on if the playlist does. So can one that others want, too, if it's shared:
// then nobody can leave it to them. With separate recordings, which ones of
// others are in the way stays a secret.
func inUse(claims []Claim, by string, others, separate bool) []string {
	var used []string
	for _, c := range claims {
		mine := slices.Contains(c.People, by)
		theirs := slices.ContainsFunc(c.People, func(p string) bool { return p != by })
		if others && !(mine && (separate || !theirs)) {
			continue
		}
		if !separate || by == auth.Admin || mine {
			used = append(used, c.ID)
		} else {
			used = append(used, "")
		}
	}
	return used
}

// RequestRefresh makes one of somebody's playlists and its guide due now.
func (l *Library) RequestRefresh(ctx context.Context, by, id string) error {
	res, err := l.db.ExecContext(ctx, `UPDATE playlists SET playlist_next_at = ?2, guide_next_at = ?2,
		playlist_generation = playlist_generation + 1, guide_generation = guide_generation + 1
		WHERE id = (SELECT p.id`+fromPlaylists+` WHERE p.id = ?3)`, by, store.Time(l.clk.Now()), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	l.poke()
	return nil
}

const (
	// minReload is how often a playlist is loaded again at most because its
	// streams don't work.
	minReload = 5 * time.Minute
	// freshGuide is how old a guide may be around a recording that follows
	// it, unless the settings want longer pauses.
	freshGuide = 30 * time.Minute
)

// ReloadPlaylist loads a playlist again, unless that was tried just now: a
// recording gets nothing from a stream, so its URL may have expired.
func (l *Library) ReloadPlaylist(ctx context.Context, id string) error {
	return l.refreshSoon(ctx, id, kindPlaylist, minReload)
}

// FreshenGuide loads a playlist's guide again if it isn't fresh, for a
// programme that is about to start or end.
func (l *Library) FreshenGuide(ctx context.Context, id string) error {
	return l.refreshSoon(ctx, id, kindGuide, max(freshGuide, l.cfg().Refresh.GuideMin.Duration))
}

// refreshSoon makes a refresh due now, unless the last try is younger than
// age. It isn't a new generation: one that runs right now is as good.
func (l *Library) refreshSoon(ctx context.Context, id, kind string, age time.Duration) error {
	now := l.clk.Now()
	res, err := l.db.ExecContext(ctx, `UPDATE playlists SET `+kind+`_next_at = ?1 WHERE id = ?2
		AND `+kind+`_next_at > ?1 AND coalesce(`+kind+`_tried_at, '') <= ?3`, store.Time(now), id, store.Time(now.Add(-age)))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		l.poke()
	}
	return nil
}

// poke wakes the refresh loop.
func (l *Library) poke() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// optTime reads a stored time; "" is the zero time.
func optTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	return store.ParseTime(s)
}
