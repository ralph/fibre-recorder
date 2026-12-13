package library

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"fibre-recorder/internal/store"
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

const channelColumns = `id, playlist_id, position, name, coalesce(number, ''), coalesce(group_title, ''), coalesce(logo, ''), coalesce(tvg_id, ''), coalesce(gone_at, '')`

func scanChannel(row scanner) (Channel, error) {
	var c Channel
	var gone string
	if err := row.Scan(&c.ID, &c.PlaylistID, &c.Position, &c.Name, &c.Number, &c.Group, &c.Logo, &c.TvgID, &gone); err != nil {
		return Channel{}, err
	}
	var err error
	c.GoneAt, err = optTime(gone)
	return c, err
}

// Channel returns one channel.
func (l *Library) Channel(ctx context.Context, id string) (Channel, error) {
	c, err := scanChannel(l.db.QueryRowContext(ctx, `SELECT `+channelColumns+` FROM channels WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Channel{}, ErrNotFound
	}
	return c, err
}

// Channels returns up to limit channels after the id after, in id order
// (stable across refreshes), optionally of one playlist.
func (l *Library) Channels(ctx context.Context, playlistID, after string, limit int) ([]Channel, error) {
	q := `SELECT ` + channelColumns + ` FROM channels WHERE id > ?`
	args := []any{after}
	if playlistID != "" {
		q += ` AND playlist_id = ?`
		args = append(args, playlistID)
	}
	rows, err := l.db.QueryContext(ctx, q+` ORDER BY id LIMIT ?`, append(args, limit)...)
	return collect(rows, err, scanChannel)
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

// Guide returns programmes overlapping [from, to), ordered by channel, start
// and title, optionally only of the given channels. No programme is longer
// than maxProgramme, which bounds start from below too, so the scan stays
// on an index.
func (l *Library) Guide(ctx context.Context, channels []string, from, to time.Time, after GuideCursor, limit int) ([]Programme, error) {
	q := `SELECT channel_id, start, end, title, coalesce(subtitle, ''), coalesce(description, ''), coalesce(episode, ''),
		coalesce(category, ''), coalesce(image, '') FROM programmes
		WHERE start < ? AND start > ? AND end > ? AND (channel_id, start, title) > (?, ?, ?)`
	args := []any{store.Time(to), store.Time(from.Add(-maxProgramme)), store.Time(from), after.ChannelID, after.Start, after.Title}
	if len(channels) > 0 {
		q += ` AND channel_id IN (?` + strings.Repeat(", ?", len(channels)-1) + `)`
		for _, c := range channels {
			args = append(args, c)
		}
	}
	rows, err := l.db.QueryContext(ctx, q+` ORDER BY channel_id, start, title LIMIT ?`, append(args, limit)...)
	return collect(rows, err, func(row scanner) (Programme, error) {
		var p Programme
		var start, end string
		if err := row.Scan(&p.ChannelID, &start, &end, &p.Title, &p.Subtitle, &p.Description, &p.Episode, &p.Category, &p.Image); err != nil {
			return Programme{}, err
		}
		var err1, err2 error
		p.Start, err1 = store.ParseTime(start)
		p.End, err2 = store.ParseTime(end)
		return p, cmp.Or(err1, err2)
	})
}
