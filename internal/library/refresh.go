package library

import (
	"bufio"
	"cmp"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"fibre-recorder/internal/egress"
	"fibre-recorder/internal/m3u"
	"fibre-recorder/internal/store"
	"fibre-recorder/internal/xmltv"

	"github.com/google/uuid"
)

// Refresh timing (decision 25).
const (
	playlistTimeout = 2 * time.Minute  // the whole download and import
	guideTimeout    = 15 * time.Minute // guides can be hundreds of megabytes
	firstRetry      = 5 * time.Minute  // after a failure; doubles up to the interval
	keepPast        = 24 * time.Hour   // past programmes stay a day (spec §4)
	guideAhead      = 14 * 24 * time.Hour
	stagingBatch    = 2000 // programmes per staging transaction
)

// ErrEmptyPlaylist is a playlist without channels. A refresh keeps the
// channels it has: an expired subscription often serves an empty list.
var ErrEmptyPlaylist = errors.New("the playlist has no channels")

// Run refreshes playlists and guides as they come due, one at a time, until
// ctx ends.
func (l *Library) Run(ctx context.Context) {
	for {
		next, err := l.refreshDue(ctx)
		if err != nil && ctx.Err() == nil {
			l.log.Error("library refresh failed", "err", err)
			next = l.clk.Now().Add(firstRetry)
		}
		wait := next.Sub(l.clk.Now())
		select {
		case <-ctx.Done():
			return
		case <-l.wake:
		case <-l.clk.After(wait):
		}
	}
}

// refreshDue runs every due refresh and returns when the next is due.
func (l *Library) refreshDue(ctx context.Context) (time.Time, error) {
	for {
		now := l.clk.Now()
		if _, err := l.db.ExecContext(ctx, `DELETE FROM programmes WHERE end < ?`, store.Time(now.Add(-keepPast))); err != nil {
			return time.Time{}, err
		}
		var id, kind string
		err := l.db.QueryRowContext(ctx, `
			SELECT id, kind FROM (
				SELECT id, 'playlist' AS kind, playlist_next_at AS due FROM playlists
				UNION ALL
				SELECT id, 'guide', guide_next_at FROM playlists
			) WHERE due <= ? ORDER BY due, kind DESC LIMIT 1`, store.Time(now)).Scan(&id, &kind)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return time.Time{}, err
		}
		if kind == "playlist" {
			err = l.RefreshPlaylist(ctx, id)
		} else {
			err = l.RefreshGuide(ctx, id)
		}
		if err != nil {
			return time.Time{}, err // nothing recorded: don't pick the same refresh again at once
		}
	}
	var next string
	err := l.db.QueryRowContext(ctx, `SELECT coalesce(min(min(playlist_next_at, guide_next_at)), '') FROM playlists`).Scan(&next)
	if err != nil {
		return time.Time{}, err
	}
	// Past programmes are pruned at least hourly, with nothing due.
	limit := l.clk.Now().Add(time.Hour)
	if next == "" {
		return limit, nil
	}
	t, err := store.ParseTime(next)
	if err != nil || t.After(limit) {
		return limit, err
	}
	return t, nil
}

// retryAt is when a refresh that failed failures times in a row runs again.
func retryAt(now time.Time, failures int, interval time.Duration) time.Time {
	d := firstRetry
	for i := 1; i < failures && d < interval; i++ {
		d *= 2
	}
	return now.Add(min(d, interval))
}

// record stores how a refresh of the source at fetched went. err must be
// redacted already (egress errors are; parser errors hold no URL). If a
// client changed the source meanwhile, nothing is stored: the change made
// a refresh of the new source due, which must stay due.
func (l *Library) record(ctx context.Context, id, kind, fetched string, interval time.Duration, err error) error {
	source := `url`
	if kind == "guide" {
		source = `coalesce(guide_url, m3u_guide_url, '')`
	}
	now := l.clk.Now()
	if err == nil {
		_, dbErr := l.db.ExecContext(ctx, `UPDATE playlists SET `+kind+`_refreshed_at = ?, `+kind+`_next_at = ?, `+kind+`_error = NULL, `+kind+`_failures = 0
			WHERE id = ? AND `+source+` = ?`, store.Time(now), store.Time(now.Add(interval)), id, fetched)
		return dbErr
	}
	var failures int
	dbErr := l.db.QueryRowContext(ctx, `UPDATE playlists SET `+kind+`_failures = `+kind+`_failures + 1, `+kind+`_error = ?
		WHERE id = ? AND `+source+` = ? RETURNING `+kind+`_failures`, err.Error(), id, fetched).Scan(&failures)
	if errors.Is(dbErr, sql.ErrNoRows) {
		return nil
	}
	if dbErr != nil {
		return dbErr
	}
	_, dbErr = l.db.ExecContext(ctx, `UPDATE playlists SET `+kind+`_next_at = ? WHERE id = ?`, store.Time(retryAt(now, failures, interval)), id)
	return dbErr
}

// RefreshPlaylist downloads a playlist and updates its channels. How it
// went is stored in the playlist's refresh state; the error is only about
// storing that.
func (l *Library) RefreshPlaylist(ctx context.Context, id string) error {
	p, err := l.Get(ctx, id)
	if err != nil {
		return err
	}
	ctx2, cancel := context.WithTimeout(ctx, playlistTimeout)
	defer cancel()
	added, err := l.importPlaylist(ctx2, p)
	if err != nil {
		l.log.Warn("playlist refresh failed", "playlist", id, "err", err)
	} else {
		l.log.Info("playlist refreshed", "playlist", id, "new_channels", added)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return l.record(ctx, id, "playlist", p.URL, l.cfg().Refresh.Playlists.Duration, err)
}

func (l *Library) importPlaylist(ctx context.Context, p Playlist) (added int, err error) {
	resp, err := l.fetch.Fetch(ctx, egress.Request{URL: p.URL, Limit: egress.MaxPlaylist})
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	parsed, err := m3u.Parse(resp.Body, resp.URL)
	if err != nil {
		return 0, err
	}
	if len(parsed.Entries) == 0 {
		return 0, ErrEmptyPlaylist
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	added, err = syncChannels(ctx, tx, p.ID, parsed.Entries, l.clk.Now())
	if err != nil {
		return 0, err
	}
	now := store.Time(l.clk.Now())
	var guide any
	if parsed.GuideURL != "" {
		guide = parsed.GuideURL
	}
	// A new guide URL from the playlist, or new channels without programmes,
	// make the guide due now.
	if _, err := tx.ExecContext(ctx, `UPDATE playlists SET
		guide_next_at = CASE WHEN ? > 0 OR (guide_url IS NULL AND m3u_guide_url IS NOT ?) THEN ? ELSE guide_next_at END,
		m3u_guide_url = ? WHERE id = ?`, added, guide, now, guide, p.ID); err != nil {
		return 0, err
	}
	return added, tx.Commit()
}

type existing struct {
	id, tvgID, name, url string
	gone                 bool
	claimed              bool
}

// syncChannels matches the playlist's entries to the stored channels so ids
// stay stable: by tvg-id, then name, then URL (spec §4). Ties go to the
// stored channel earliest in the playlist. Stored channels left over are
// marked gone; entries left over become new channels.
func syncChannels(ctx context.Context, tx *sql.Tx, playlistID string, entries []m3u.Entry, now time.Time) (added int, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, coalesce(tvg_id, ''), name, stream_url, gone_at IS NOT NULL FROM channels WHERE playlist_id = ? ORDER BY position`, playlistID)
	if err != nil {
		return 0, err
	}
	var old []*existing
	for rows.Next() {
		e := &existing{}
		if err := rows.Scan(&e.id, &e.tvgID, &e.name, &e.url, &e.gone); err != nil {
			rows.Close()
			return 0, err
		}
		old = append(old, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	for i := range entries {
		if entries[i].Name == "" {
			entries[i].Name = cmp.Or(entries[i].TvgID, fmt.Sprintf("Channel %d", i+1)) // a bare URL list
		}
	}
	// Passes from the strictest match to the loosest, so a channel that
	// matches on everything is never taken by a looser match first.
	type key func(tvgID, name, url string) string
	passes := []key{
		func(t, n, u string) string { return t + "\x00" + n + "\x00" + u },
		func(t, n, _ string) string { return t + "\x00" + n },
		func(t, _, _ string) string { return t },
		func(_, n, _ string) string { return n },
		func(_, _, u string) string { return u },
	}
	match := make([]*existing, len(entries))
	for pi, k := range passes {
		index := map[string][]*existing{}
		for _, e := range old {
			if !e.claimed && (pi > 2 || e.tvgID != "") {
				kk := k(e.tvgID, e.name, e.url)
				index[kk] = append(index[kk], e)
			}
		}
		for i, en := range entries {
			if match[i] != nil || (pi <= 2 && en.TvgID == "") {
				continue
			}
			cands := index[k(en.TvgID, en.Name, en.URL)]
			for len(cands) > 0 && cands[0].claimed {
				cands = cands[1:]
			}
			if len(cands) > 0 {
				cands[0].claimed = true
				match[i] = cands[0]
			}
		}
	}

	ts := store.Time(now)
	upd, err := tx.PrepareContext(ctx, `UPDATE channels SET position = ?, name = ?, number = ?, group_title = ?, logo = ?, tvg_id = ?, tvg_name = ?,
		stream_url = ?, user_agent = ?, referrer = ?, updated_at = ?, gone_at = NULL WHERE id = ?`)
	if err != nil {
		return 0, err
	}
	defer upd.Close()
	ins, err := tx.PrepareContext(ctx, `INSERT INTO channels (id, playlist_id, position, name, number, group_title, logo, tvg_id, tvg_name,
		stream_url, user_agent, referrer, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, err
	}
	defer ins.Close()
	for i, en := range entries {
		f := []any{i, en.Name, null(en.Number), null(en.Group), null(en.Logo), null(en.TvgID), null(en.TvgName), en.URL, null(en.UserAgent), null(en.Referrer)}
		if m := match[i]; m != nil {
			_, err = upd.ExecContext(ctx, append(f, ts, m.id)...)
		} else {
			added++
			_, err = ins.ExecContext(ctx, append(append([]any{uuid.Must(uuid.NewV7()).String(), playlistID}, f...), ts, ts)...)
		}
		if err != nil {
			return 0, err
		}
	}
	for _, e := range old {
		if !e.claimed && !e.gone {
			if _, err := tx.ExecContext(ctx, `UPDATE channels SET gone_at = ?, updated_at = ? WHERE id = ?`, ts, ts, e.id); err != nil {
				return 0, err
			}
		}
	}
	return added, nil
}

func null(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// RefreshGuide downloads a playlist's guide and replaces its programmes,
// recording the outcome like RefreshPlaylist.
func (l *Library) RefreshGuide(ctx context.Context, id string) error {
	p, err := l.Get(ctx, id)
	if err != nil {
		return err
	}
	interval := l.cfg().Refresh.Guide.Duration
	if p.EffectiveGuideURL() == "" {
		// Nothing to fetch: not an error, but look again with the next
		// playlist refresh, which may bring a url-tvg.
		_, err := l.db.ExecContext(ctx, `UPDATE playlists SET guide_next_at = ?, guide_error = NULL, guide_failures = 0 WHERE id = ?`,
			store.Time(l.clk.Now().Add(interval)), id)
		return err
	}
	ctx2, cancel := context.WithTimeout(ctx, guideTimeout)
	defer cancel()
	n, err := l.importGuide(ctx2, p)
	if err != nil {
		l.log.Warn("guide refresh failed", "playlist", id, "err", err)
	} else {
		l.log.Info("guide refreshed", "playlist", id, "programmes", n)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return l.record(ctx, id, "guide", p.EffectiveGuideURL(), interval, err)
}

// guideMatch finds the playlist channels a guide channel belongs to: by
// tvg-id, else by display name against the channels' names.
type guideMatch struct {
	byTvgID map[string][]string
	byName  map[string][]string
	guide   map[string][]string // guide channel id → playlist channel ids, as learned
}

func normName(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }

func (l *Library) newGuideMatch(ctx context.Context, playlistID string) (*guideMatch, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT id, coalesce(tvg_id, ''), name, coalesce(tvg_name, '') FROM channels WHERE playlist_id = ? AND gone_at IS NULL`, playlistID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := &guideMatch{byTvgID: map[string][]string{}, byName: map[string][]string{}, guide: map[string][]string{}}
	for rows.Next() {
		var id, tvg, name, tvgName string
		if err := rows.Scan(&id, &tvg, &name, &tvgName); err != nil {
			return nil, err
		}
		if tvg != "" {
			m.byTvgID[strings.ToLower(tvg)] = append(m.byTvgID[strings.ToLower(tvg)], id)
		} else {
			// Only channels without a tvg-id are matched by name: a tvg-id
			// the guide doesn't know means no guide, not a guess.
			for _, n := range []string{name, tvgName} {
				if n = normName(n); n != "" {
					m.byName[n] = append(m.byName[n], id)
				}
			}
		}
	}
	return m, rows.Err()
}

func (m *guideMatch) channel(c xmltv.Channel) {
	key := strings.ToLower(c.ID)
	if ids := m.byTvgID[key]; len(ids) > 0 {
		m.guide[key] = ids
		return
	}
	for _, n := range append([]string{c.ID}, c.Names...) {
		if ids := m.byName[normName(n)]; len(ids) > 0 {
			m.guide[key] = ids
			return
		}
	}
}

func (m *guideMatch) channels(guideID string) []string {
	key := strings.ToLower(guideID)
	if ids, ok := m.guide[key]; ok {
		return ids
	}
	// A programme before (or without) its <channel>: tvg-id, or the id as a name.
	if ids := m.byTvgID[key]; len(ids) > 0 {
		return ids
	}
	return m.byName[normName(guideID)]
}

func (l *Library) importGuide(ctx context.Context, p Playlist) (int, error) {
	match, err := l.newGuideMatch(ctx, p.ID)
	if err != nil {
		return 0, err
	}
	resp, err := l.fetch.Fetch(ctx, egress.Request{URL: p.EffectiveGuideURL(), Limit: egress.MaxGuide})
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, err := maybeGunzip(resp.Body)
	if err != nil {
		return 0, err
	}
	if _, err := l.db.ExecContext(ctx, `DELETE FROM guide_staging`); err != nil {
		return 0, err
	}
	now := l.clk.Now()
	from, to := now.Add(-keepPast), now.Add(guideAhead)
	st := &stager{l: l, ctx: ctx}
	parseErr := xmltv.Parse(body, xmltv.Handler{
		Channel: func(c xmltv.Channel) error { match.channel(c); return nil },
		Programme: func(pr xmltv.Programme) error {
			if pr.Start.After(to) || (!pr.End.IsZero() && pr.End.Before(from)) {
				return nil
			}
			for _, ch := range match.channels(pr.Channel) {
				if err := st.add(ch, pr); err != nil {
					return err
				}
			}
			return nil
		},
	})
	if err := st.flush(); err != nil {
		return 0, err
	}
	if parseErr != nil {
		return 0, fmt.Errorf("guide: %w", parseErr)
	}
	return l.swapGuide(ctx, p.ID, now)
}

// maybeGunzip unpacks a .xml.gz guide (served as a file, so the transport
// doesn't decode it), capped like an uncompressed guide.
func maybeGunzip(r io.Reader) (io.Reader, error) {
	br := bufio.NewReader(r)
	magic, _ := br.Peek(2)
	if len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return nil, fmt.Errorf("guide: %w", err)
		}
		return egress.LimitReader(zr, egress.MaxGuide), nil
	}
	return br, nil
}

// stager writes programmes to guide_staging in batches.
type stager struct {
	l     *Library
	ctx   context.Context
	batch [][]any
}

func (s *stager) add(channelID string, p xmltv.Programme) error {
	end := ""
	if !p.End.IsZero() {
		end = store.Time(p.End)
	}
	s.batch = append(s.batch, []any{channelID, store.Time(p.Start), end, p.Title, null(p.Subtitle), null(p.Description),
		null(p.Episode), null(p.Category), null(p.Image)})
	if len(s.batch) >= stagingBatch {
		return s.flush()
	}
	return nil
}

func (s *stager) flush() error {
	if len(s.batch) == 0 {
		return nil
	}
	tx, err := s.l.db.BeginTx(s.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(s.ctx, `INSERT OR IGNORE INTO guide_staging
		(channel_id, start, end, title, subtitle, description, episode, category, image) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, row := range s.batch {
		if _, err := stmt.ExecContext(s.ctx, row...); err != nil {
			return err
		}
	}
	s.batch = s.batch[:0]
	return tx.Commit()
}

// swapGuide fills missing end times from the next programme, then replaces
// the playlist's current and future programmes with the staged ones. Past
// programmes the new guide no longer lists stay for their day.
func (l *Library) swapGuide(ctx context.Context, playlistID string, now time.Time) (int, error) {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	stmts := []string{
		`UPDATE guide_staging SET end = coalesce((SELECT min(n.start) FROM guide_staging n
			WHERE n.channel_id = guide_staging.channel_id AND n.start > guide_staging.start), '') WHERE end = ''`,
		`DELETE FROM guide_staging WHERE end = '' OR end <= start`,
		`DELETE FROM programmes WHERE end > ? AND channel_id IN (SELECT id FROM channels WHERE playlist_id = ?)`,
	}
	for i, q := range stmts {
		var args []any
		if i == 2 {
			args = []any{store.Time(now), playlistID}
		}
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return 0, err
		}
	}
	res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO programmes SELECT * FROM guide_staging`)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM guide_staging`); err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), tx.Commit()
}

// Stream is what capture needs to open a channel (spec §6.1).
type Stream struct {
	URL       string // secret
	UserAgent string
	Referrer  string
}

// Header is the request header the playlist asked for.
func (s Stream) Header() http.Header {
	h := http.Header{}
	if s.UserAgent != "" {
		h.Set("User-Agent", s.UserAgent)
	}
	if s.Referrer != "" {
		h.Set("Referer", s.Referrer)
	}
	return h
}

// StreamFor resolves a channel to its current stream URL.
func (l *Library) StreamFor(ctx context.Context, channelID string) (Stream, error) {
	var s Stream
	err := l.db.QueryRowContext(ctx, `SELECT stream_url, coalesce(user_agent, ''), coalesce(referrer, '') FROM channels WHERE id = ?`, channelID).
		Scan(&s.URL, &s.UserAgent, &s.Referrer)
	if errors.Is(err, sql.ErrNoRows) {
		return Stream{}, ErrNotFound
	}
	return s, err
}
