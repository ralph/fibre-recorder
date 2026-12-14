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
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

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

// checkURL accepts absolute http and https URLs. The message never quotes
// the URL: it is a secret.
func checkURL(field, s string, required bool) (string, error) {
	s = strings.TrimSpace(s)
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

// normalize checks the fields in is set and returns them as columns, in
// a fixed order. An empty client_ref, guide_url or a connection_limit of 0
// become NULL.
func normalize(in Input) ([]column, error) {
	var cols []column
	text := func(name string, v *string, max int, required bool) error {
		if v == nil {
			return nil
		}
		s, err := cleanText(name, *v, max, required)
		if required {
			cols = append(cols, column{name, s})
		} else {
			cols = append(cols, column{name, store.Null(s)})
		}
		return err
	}
	link := func(name string, v *string, required bool) error {
		if v == nil {
			return nil
		}
		s, err := checkURL(name, *v, required)
		if required {
			cols = append(cols, column{name, s})
		} else {
			cols = append(cols, column{name, store.Null(s)})
		}
		return err
	}
	if err := cmp.Or(
		text("name", in.Name, MaxName, true),
		text("client_ref", in.ClientRef, MaxClientRef, false),
		link("url", in.URL, true),
		link("guide_url", in.GuideURL, false),
	); err != nil {
		return nil, err
	}
	if v := in.ConnectionLimit; v != nil {
		if *v < 0 || *v > MaxConnectionLimit {
			return nil, invalid("connection_limit must be 1 to %d, or 0 for none", MaxConnectionLimit)
		}
		var limit any
		if *v > 0 {
			limit = *v
		}
		cols = append(cols, column{"connection_limit", limit})
	}
	return cols, nil
}

const playlistColumns = `p.id, p.name, coalesce(p.client_ref, ''), p.url, coalesce(p.guide_url, ''), coalesce(p.m3u_guide_url, ''),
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

// Get returns one playlist.
func (l *Library) Get(ctx context.Context, id string) (Playlist, error) {
	p, err := scanPlaylist(l.db.QueryRowContext(ctx, `SELECT `+playlistColumns+` FROM playlists p WHERE p.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Playlist{}, ErrNotFound
	}
	return p, err
}

// List returns up to limit playlists after the id after, in id order.
func (l *Library) List(ctx context.Context, after string, limit int) ([]Playlist, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT `+playlistColumns+` FROM playlists p WHERE p.id > ? ORDER BY p.id LIMIT ?`, after, limit)
	return store.Collect(rows, err, scanPlaylist)
}

// Add stores a new playlist and schedules its first refresh. A client_ref
// the library already has replaces that playlist instead (created false),
// fields left out included: a client syncing its playlists to several
// devices adds each once, with its whole current state.
func (l *Library) Add(ctx context.Context, in Input) (p Playlist, created bool, err error) {
	if in.Name == nil || in.URL == nil {
		return Playlist{}, false, invalid("name and url are required")
	}
	cols, err := normalize(in)
	if err != nil {
		return Playlist{}, false, err
	}
	ref := ""
	if in.ClientRef != nil {
		ref = strings.TrimSpace(*in.ClientRef)
	}
	if ref != "" {
		if p, err := l.replace(ctx, ref, in); !errors.Is(err, ErrNotFound) {
			return p, false, err
		}
	}
	id, err := l.insert(ctx, cols, ref)
	if ref != "" && (store.IsUnique(err) || errors.Is(err, errRefExists)) {
		// Another device added the same client_ref meanwhile.
		p, err := l.replace(ctx, ref, in)
		return p, false, err
	}
	if err != nil {
		return Playlist{}, false, err
	}
	l.poke()
	p, err = l.Get(ctx, id)
	return p, true, err
}

// replace updates the playlist with client_ref ref to in, clearing the
// optional fields in leaves out. ErrNotFound: no such client_ref.
func (l *Library) replace(ctx context.Context, ref string, in Input) (Playlist, error) {
	var id string
	err := l.db.QueryRowContext(ctx, `SELECT id FROM playlists WHERE client_ref = ?`, ref).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return Playlist{}, ErrNotFound
	}
	if err != nil {
		return Playlist{}, err
	}
	in.GuideURL = cmp.Or(in.GuideURL, new(string))
	in.ConnectionLimit = cmp.Or(in.ConnectionLimit, new(int))
	return l.Update(ctx, id, in)
}

// errRefExists is an insert whose client_ref is taken: replace instead.
var errRefExists = errors.New("client_ref exists")

func (l *Library) insert(ctx context.Context, cols []column, ref string) (string, error) {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	// Checked in the transaction, before the cap: a second device adding
	// the same playlist at 99 playlists must update, not hit the limit.
	if ref != "" {
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM playlists WHERE client_ref = ?`, ref).Scan(&one)
		if err == nil {
			return "", errRefExists
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM playlists`).Scan(&n); err != nil {
		return "", err
	}
	if n >= MaxPlaylists {
		return "", ErrTooMany
	}
	id := uuid.Must(uuid.NewV7()).String()
	now := store.Time(l.clk.Now())
	names := []string{"id", "created_at", "updated_at", "playlist_next_at", "guide_next_at"}
	vals := []any{id, now, now, now, now}
	for _, c := range cols {
		names = append(names, c.name)
		vals = append(vals, c.val)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO playlists (`+strings.Join(names, ", ")+`) VALUES (?`+strings.Repeat(", ?", len(names)-1)+`)`, vals...); err != nil {
		return "", err
	}
	return id, tx.Commit()
}

// Update changes the fields in sets. A new url makes the playlist (and so
// its guide) due now; a new guide_url makes the guide due now.
func (l *Library) Update(ctx context.Context, id string, in Input) (Playlist, error) {
	cols, err := normalize(in)
	if err != nil {
		return Playlist{}, err
	}
	if len(cols) > 0 {
		now := store.Time(l.clk.Now())
		// SET expressions all see the row as it was, so the CASEs compare
		// against the old URLs.
		sets := []string{"updated_at = ?"}
		args := []any{now}
		for _, c := range cols {
			switch c.name {
			case "url":
				sets = append(sets, "playlist_next_at = CASE WHEN url = ? THEN playlist_next_at ELSE ? END",
					"playlist_generation = playlist_generation + (url IS NOT ?)")
				args = append(args, c.val, now, c.val)
			case "guide_url":
				sets = append(sets, "guide_next_at = CASE WHEN guide_url IS ? THEN guide_next_at ELSE ? END",
					"guide_generation = guide_generation + (guide_url IS NOT ?)")
				args = append(args, c.val, now, c.val)
			case "client_ref":
				if c.val == nil {
					continue // a client_ref is never removed
				}
			}
			sets = append(sets, c.name+" = ?")
			args = append(args, c.val)
		}
		res, err := l.db.ExecContext(ctx, `UPDATE playlists SET `+strings.Join(sets, ", ")+` WHERE id = ?`, append(args, id)...)
		if store.IsUnique(err) {
			return Playlist{}, invalid("client_ref is used by another playlist")
		}
		if err != nil {
			return Playlist{}, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return Playlist{}, ErrNotFound
		}
		l.poke()
	}
	return l.Get(ctx, id)
}

// InUseError is a playlist that can't be deleted, because these recordings
// still need its channels.
type InUseError struct{ Recordings []string }

func (e *InUseError) Error() string {
	return "recordings on this playlist's channels are scheduled or running"
}

// Delete removes a playlist with its channels and guide. Finished recordings
// stay.
func (l *Library) Delete(ctx context.Context, id string) error {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Those are the scheduler's Recording.claims, after its lapse.
	rows, err := tx.QueryContext(ctx, `SELECT r.id FROM recordings r JOIN channels c ON c.id = r.channel_id
		WHERE c.playlist_id = ? AND r.state <> 'done' AND (r.state IN ('scheduled', 'waiting') OR r.state = 'recording' AND r.effective_end > ?)
		ORDER BY r.id`, id, store.Time(l.clk.Now()))
	used, err := store.Collect(rows, err, func(row store.Scanner) (id string, err error) { err = row.Scan(&id); return id, err })
	if err != nil {
		return err
	}
	if len(used) > 0 {
		return &InUseError{used}
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM playlists WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// RequestRefresh makes a playlist and its guide due now.
func (l *Library) RequestRefresh(ctx context.Context, id string) error {
	now := store.Time(l.clk.Now())
	res, err := l.db.ExecContext(ctx, `UPDATE playlists SET playlist_next_at = ?, guide_next_at = ?,
		playlist_generation = playlist_generation + 1, guide_generation = guide_generation + 1 WHERE id = ?`, now, now, id)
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
