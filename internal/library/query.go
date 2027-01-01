package library

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/ralph/fibre-recorder/internal/auth"
	"github.com/ralph/fibre-recorder/internal/store"
)

// Channel is a playlist entry as the API shows it: never the stream URL.
type Channel struct {
	ID         string
	PlaylistID string
	Position   int
	Name       string
	Number     string
	Group      string
	Logo       string
	TvgID      string
	GoneAt     time.Time // zero while the playlist lists it
}

const channelColumns = `c.id, playlist_id, position, name, coalesce(number, ''), coalesce(group_title, ''), coalesce(logo, ''), coalesce(tvg_id, ''), coalesce(gone_at, '')`

func scanChannel(row store.Scanner) (Channel, error) {
	var c Channel
	var gone string
	if err := row.Scan(&c.ID, &c.PlaylistID, &c.Position, &c.Name, &c.Number, &c.Group, &c.Logo, &c.TvgID, &gone); err != nil {
		return Channel{}, err
	}
	var err error
	c.GoneAt, err = optTime(gone)
	return c, err
}

// Channel returns a channel of somebody's playlists.
func (l *Library) Channel(ctx context.Context, by, id string) (Channel, error) {
	c, err := scanChannel(l.db.QueryRowContext(ctx, `SELECT `+channelColumns+` FROM channels c WHERE `+Has+` AND c.id = ?`, by, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Channel{}, ErrNotFound
	}
	return c, err
}

// Channels returns up to limit channels of somebody's playlists after the id
// after, in id order (stable across refreshes), optionally of one playlist.
func (l *Library) Channels(ctx context.Context, by, playlistID, after string, limit int) ([]Channel, error) {
	q := `SELECT ` + channelColumns + ` FROM channels c WHERE c.id > ?`
	args := []any{after}
	if by != auth.Admin { // not Has, which would look at everybody's channels
		q += ` AND playlist_id IN (SELECT playlist_id FROM playlist_people WHERE person_id = ?)`
		args = append(args, by)
	}
	if playlistID != "" {
		q += ` AND playlist_id = ?`
		args = append(args, playlistID)
	}
	rows, err := l.db.QueryContext(ctx, q+` ORDER BY c.id LIMIT ?`, append(args, limit)...)
	return store.Collect(rows, err, scanChannel)
}

// Programme is a guide entry. (ChannelID, Start, Title) identifies it.
type Programme struct {
	ChannelID   string
	Start, End  time.Time
	Title       string
	Subtitle    string
	Description string
	Episode     string
	Category    string
	Image       string
}

const programmeColumns = `channel_id, start, end, title, coalesce(subtitle, ''), coalesce(description, ''), coalesce(episode, ''),
	coalesce(category, ''), coalesce(image, '')`

func scanProgramme(row store.Scanner) (Programme, error) {
	var p Programme
	var start, end string
	if err := row.Scan(&p.ChannelID, &start, &end, &p.Title, &p.Subtitle, &p.Description, &p.Episode, &p.Category, &p.Image); err != nil {
		return Programme{}, err
	}
	var err1, err2 error
	p.Start, err1 = store.ParseTime(start)
	p.End, err2 = store.ParseTime(end)
	return p, cmp.Or(err1, err2)
}

// Programme returns the programme with this title that starts on a channel at
// a time.
func (l *Library) Programme(ctx context.Context, channelID string, start time.Time, title string) (Programme, error) {
	p, err := scanProgramme(l.db.QueryRowContext(ctx, `SELECT `+programmeColumns+` FROM programmes WHERE channel_id = ? AND start = ? AND title = ?`,
		channelID, store.Time(start), title))
	if errors.Is(err, sql.ErrNoRows) {
		return Programme{}, ErrNotFound
	}
	return p, err
}

// Showings returns the programmes on a channel that start in [from, to] and
// whose title is one that is wants, in that order.
func (l *Library) Showings(ctx context.Context, channelID string, is func(title string) bool, from, to time.Time) ([]Programme, error) {
	const where = ` FROM programmes WHERE channel_id = ? AND start >= ? AND start <= ?`
	args := []any{channelID, store.Time(from), store.Time(to)}
	// The titles first: the rest is long, and most of it is other shows.
	rows, err := l.db.QueryContext(ctx, `SELECT DISTINCT title`+where, args...)
	titles, err := store.Collect(rows, err, func(row store.Scanner) (t string, err error) { return t, row.Scan(&t) })
	if err != nil {
		return nil, err
	}
	titles = slices.DeleteFunc(titles, func(t string) bool { return !is(t) })
	if len(titles) == 0 {
		return nil, nil
	}
	for _, t := range titles {
		args = append(args, t)
	}
	rows, err = l.db.QueryContext(ctx, `SELECT `+programmeColumns+where+` AND title IN (?`+strings.Repeat(", ?", len(titles)-1)+`) ORDER BY start, title`, args...)
	return store.Collect(rows, err, scanProgramme)
}

// OnAir returns what is on a channel at a time, according to the guide. Of
// several the one that started last counts.
func (l *Library) OnAir(ctx context.Context, channelID string, at time.Time) (Programme, error) {
	p, err := scanProgramme(l.db.QueryRowContext(ctx, `SELECT `+programmeColumns+` FROM programmes
		WHERE channel_id = ? AND start <= ? AND start > ? AND end > ? ORDER BY start DESC, title LIMIT 1`,
		channelID, store.Time(at), store.Time(at.Add(-maxProgramme)), store.Time(at)))
	if errors.Is(err, sql.ErrNoRows) {
		return Programme{}, ErrNotFound
	}
	return p, err
}

// GuideCursor is where a guide page continues: after this programme.
type GuideCursor struct {
	ChannelID, Start, Title string
}

// Key encodes the cursor for writePage.
func (c GuideCursor) Key() string { return c.ChannelID + "\x00" + c.Start + "\x00" + c.Title }

// ParseGuideCursor reads Key's encoding; "" is the start.
func ParseGuideCursor(s string) (GuideCursor, bool) {
	if s == "" {
		return GuideCursor{}, true
	}
	p := strings.SplitN(s, "\x00", 3)
	if len(p) != 3 {
		return GuideCursor{}, false
	}
	return GuideCursor{p[0], p[1], p[2]}, true
}

// CursorAfter is the cursor that continues after the programme with this
// identity.
func CursorAfter(channelID string, start time.Time, title string) GuideCursor {
	return GuideCursor{channelID, store.Time(start), title}
}

// Guide returns programmes on somebody's channels overlapping [from, to),
// ordered by channel, start and title, optionally only of the given
// channels. No programme is longer than maxProgramme, which bounds start from
// below too, so the scan stays on an index.
func (l *Library) Guide(ctx context.Context, by string, channels []string, from, to time.Time, after GuideCursor, limit int) ([]Programme, error) {
	q := `SELECT ` + programmeColumns + ` FROM programmes
		WHERE start < ? AND start > ? AND end > ? AND (channel_id, start, title) > (?, ?, ?)`
	args := []any{store.Time(to), store.Time(from.Add(-maxProgramme)), store.Time(from), after.ChannelID, after.Start, after.Title}
	if len(channels) > 0 {
		q += ` AND channel_id IN (?` + strings.Repeat(", ?", len(channels)-1) + `)`
		for _, c := range channels {
			args = append(args, c)
		}
	}
	// Whose channels these are: each is looked up if there are few. Otherwise
	// the person's channels lead to the programmes, already in order.
	switch {
	case by == auth.Admin:
	case len(channels) > 0:
		q += ` AND EXISTS (SELECT 1 FROM channels c JOIN playlist_people l USING (playlist_id) WHERE c.id = channel_id AND l.person_id = ?)`
		args = append(args, by)
	default:
		q += ` AND channel_id IN (SELECT c.id FROM channels c JOIN playlist_people l USING (playlist_id) WHERE c.id >= ? AND l.person_id = ?)`
		args = append(args, after.ChannelID, by)
	}
	rows, err := l.db.QueryContext(ctx, q+` ORDER BY channel_id, start, title LIMIT ?`, append(args, limit)...)
	return store.Collect(rows, err, scanProgramme)
}
