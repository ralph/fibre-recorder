// Package library keeps playlists, their channels and the guide, and
// refreshes them (spec §3, §4, decisions 2 and 25).
package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/config"
	"fibre-recorder/internal/egress"
	"fibre-recorder/internal/store"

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
	Error       string // the last failure, redacted; empty after a success
	Failures    int    // in a row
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
	if s == "" {
		if required {
			return "", invalid("%s is required", field)
		}
		return "", nil
	}
	u, err := url.Parse(s)
	switch {
	case len(s) > MaxURL:
		return "", invalid("%s is longer than %d characters", field, MaxURL)
	case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "":
		return "", invalid("%s must be an absolute http or https URL", field)
	}
	return s, nil
}

const playlistColumns = `p.id, p.name, coalesce(p.client_ref, ''), p.url, coalesce(p.guide_url, ''), coalesce(p.m3u_guide_url, ''),
	coalesce(p.connection_limit, 0), p.created_at, p.updated_at,
	coalesce(p.playlist_refreshed_at, ''), p.playlist_next_at, coalesce(p.playlist_error, ''), p.playlist_failures,
	coalesce(p.guide_refreshed_at, ''), p.guide_next_at, coalesce(p.guide_error, ''), p.guide_failures,
	(SELECT count(*) FROM channels c WHERE c.playlist_id = p.id AND c.gone_at IS NULL)`

func scanPlaylist(row interface{ Scan(...any) error }) (Playlist, error) {
	var p Playlist
	var created, updated, pRef, pNext, gRef, gNext string
	if err := row.Scan(&p.ID, &p.Name, &p.ClientRef, &p.URL, &p.GuideURL, &p.M3UGuideURL, &p.ConnectionLimit,
		&created, &updated, &pRef, &pNext, &p.Playlist.Error, &p.Playlist.Failures,
		&gRef, &gNext, &p.Guide.Error, &p.Guide.Failures, &p.Channels); err != nil {
		return Playlist{}, err
	}
	for _, f := range []struct {
		s string
		t *time.Time
	}{{created, &p.CreatedAt}, {updated, &p.UpdatedAt}, {pRef, &p.Playlist.RefreshedAt}, {pNext, &p.Playlist.NextAt}, {gRef, &p.Guide.RefreshedAt}, {gNext, &p.Guide.NextAt}} {
		if f.s == "" {
			continue
		}
		t, err := store.ParseTime(f.s)
		if err != nil {
			return Playlist{}, err
		}
		*f.t = t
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
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Playlist{}
	for rows.Next() {
		p, err := scanPlaylist(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Add stores a new playlist and schedules its first refresh. A client_ref
// the library already has updates that playlist instead (created false):
// a client syncing its playlists to several devices adds each once.
func (l *Library) Add(ctx context.Context, in Input) (p Playlist, created bool, err error) {
	if in.Name == nil || in.URL == nil {
		return Playlist{}, false, invalid("name and url are required")
	}
	if in.ClientRef != nil && strings.TrimSpace(*in.ClientRef) != "" {
		var id string
		err := l.db.QueryRowContext(ctx, `SELECT id FROM playlists WHERE client_ref = ?`, strings.TrimSpace(*in.ClientRef)).Scan(&id)
		if err == nil {
			p, err := l.Update(ctx, id, in)
			return p, false, err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return Playlist{}, false, err
		}
	}
	name, err := cleanText("name", *in.Name, MaxName, true)
	if err != nil {
		return Playlist{}, false, err
	}
	u, err := checkURL("url", *in.URL, true)
	if err != nil {
		return Playlist{}, false, err
	}
	var ref, guide any
	if in.ClientRef != nil {
		r, err := cleanText("client_ref", *in.ClientRef, MaxClientRef, false)
		if err != nil {
			return Playlist{}, false, err
		}
		if r != "" {
			ref = r
		}
	}
	if in.GuideURL != nil {
		g, err := checkURL("guide_url", *in.GuideURL, false)
		if err != nil {
			return Playlist{}, false, err
		}
		if g != "" {
			guide = g
		}
	}
	limit, err := connectionLimit(in.ConnectionLimit)
	if err != nil {
		return Playlist{}, false, err
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return Playlist{}, false, err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM playlists`).Scan(&n); err != nil {
		return Playlist{}, false, err
	}
	if n >= MaxPlaylists {
		return Playlist{}, false, ErrTooMany
	}
	id := uuid.Must(uuid.NewV7()).String()
	now := store.Time(l.clk.Now())
	if _, err := tx.ExecContext(ctx, `INSERT INTO playlists
		(id, name, client_ref, url, guide_url, connection_limit, created_at, updated_at, playlist_next_at, guide_next_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, name, ref, u, guide, limit, now, now, now, now); err != nil {
		return Playlist{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return Playlist{}, false, err
	}
	l.poke()
	p, err = l.Get(ctx, id)
	return p, true, err
}

func connectionLimit(v *int) (any, error) {
	switch {
	case v == nil || *v == 0:
		return nil, nil
	case *v < 0 || *v > MaxConnectionLimit:
		return nil, invalid("connection_limit must be 1 to %d, or 0 for none", MaxConnectionLimit)
	}
	return *v, nil
}

// Update changes a playlist. A new url makes the playlist (and so its
// guide) due now; a new guide_url makes the guide due now.
func (l *Library) Update(ctx context.Context, id string, in Input) (Playlist, error) {
	sets := []string{}
	args := []any{}
	set := func(col string, v any) { sets = append(sets, col+" = ?"); args = append(args, v) }
	now := store.Time(l.clk.Now())
	if in.Name != nil {
		name, err := cleanText("name", *in.Name, MaxName, true)
		if err != nil {
			return Playlist{}, err
		}
		set("name", name)
	}
	if in.URL != nil {
		u, err := checkURL("url", *in.URL, true)
		if err != nil {
			return Playlist{}, err
		}
		sets = append(sets, "playlist_next_at = CASE WHEN url = ? THEN playlist_next_at ELSE ? END")
		args = append(args, u, now)
		set("url", u)
	}
	if in.GuideURL != nil {
		g, err := checkURL("guide_url", *in.GuideURL, false)
		if err != nil {
			return Playlist{}, err
		}
		var v any
		if g != "" {
			v = g
		}
		sets = append(sets, "guide_next_at = CASE WHEN guide_url IS ? THEN guide_next_at ELSE ? END")
		args = append(args, v, now)
		set("guide_url", v)
	}
	if in.ConnectionLimit != nil {
		v, err := connectionLimit(in.ConnectionLimit)
		if err != nil {
			return Playlist{}, err
		}
		set("connection_limit", v)
	}
	if in.ClientRef != nil {
		r, err := cleanText("client_ref", *in.ClientRef, MaxClientRef, false)
		if err != nil {
			return Playlist{}, err
		}
		if r != "" {
			set("client_ref", r)
		}
	}
	if len(sets) > 0 {
		set("updated_at", now)
		args = append(args, id)
		res, err := l.db.ExecContext(ctx, `UPDATE playlists SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE constraint failed: playlists.client_ref") {
				return Playlist{}, invalid("client_ref is used by another playlist")
			}
			return Playlist{}, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return Playlist{}, ErrNotFound
		}
		l.poke()
	}
	return l.Get(ctx, id)
}

// Delete removes a playlist with its channels and guide.
func (l *Library) Delete(ctx context.Context, id string) error {
	res, err := l.db.ExecContext(ctx, `DELETE FROM playlists WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// RequestRefresh makes a playlist and its guide due now.
func (l *Library) RequestRefresh(ctx context.Context, id string) error {
	now := store.Time(l.clk.Now())
	res, err := l.db.ExecContext(ctx, `UPDATE playlists SET playlist_next_at = ?, guide_next_at = ? WHERE id = ?`, now, now, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	l.poke()
	return nil
}

// poke wakes the refresh loop.
func (l *Library) poke() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}
