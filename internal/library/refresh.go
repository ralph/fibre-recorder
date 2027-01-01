package library

import (
	"bufio"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ralph/fibre-recorder/internal/egress"
	"github.com/ralph/fibre-recorder/internal/m3u"
	"github.com/ralph/fibre-recorder/internal/store"
	"github.com/ralph/fibre-recorder/internal/xmltv"

	"github.com/google/uuid"
)

// Refresh timing (decision 25).
const (
	playlistTimeout = 2 * time.Minute  // the whole download and import
	guideTimeout    = 15 * time.Minute // guides can be hundreds of megabytes
	firstRetry      = 5 * time.Minute  // after a failure; doubles up to the interval
	keepPast        = 24 * time.Hour   // past programmes stay a day (spec §4)
	guideAhead      = 14 * 24 * time.Hour
	maxProgramme    = 24 * time.Hour // longer entries are guide filler, and the bound keeps guide queries on the index
	stagingBatch    = 2000           // programmes per staging transaction
)

// ErrEmptyPlaylist is a playlist without channels. A refresh keeps the
// channels it has: an expired subscription often serves an empty list.
var ErrEmptyPlaylist = errors.New("the playlist has no channels")

// The two things a playlist refreshes. Each has its own columns:
// <kind>_next_at, <kind>_refreshed_at, <kind>_error, <kind>_failures.
const (
	kindPlaylist = "playlist"
	kindGuide    = "guide"
)

// Run refreshes playlists and guides as they come due, one at a time, until
// ctx ends.
func (l *Library) Run(ctx context.Context) {
	for {
		next, err := l.refreshDue(ctx)
		if err != nil && ctx.Err() == nil {
			l.log.Error("library refresh failed", "err", err)
			next = l.clk.Now().Add(firstRetry)
		}
		select {
		case <-ctx.Done():
			return
		case <-l.wake:
		case <-l.clk.After(next.Sub(l.clk.Now())):
		}
	}
}

// refreshDue prunes old programmes, runs every due refresh and returns when
// the next is due.
func (l *Library) refreshDue(ctx context.Context) (time.Time, error) {
	for {
		// Before every job, so a backlog of slow guides never delays it.
		// start bounds the scan on programmes_time: whatever ended before
		// the cutoff also started before it.
		cutoff := store.Time(l.clk.Now().Add(-keepPast))
		if _, err := l.db.ExecContext(ctx, `DELETE FROM programmes WHERE start < ? AND end < ?`, cutoff, cutoff); err != nil {
			return time.Time{}, err
		}
		var id, kind string
		err := l.db.QueryRowContext(ctx, `
			SELECT id, kind FROM (
				SELECT id, 'playlist' AS kind, playlist_next_at AS due FROM playlists
				UNION ALL
				SELECT id, 'guide', guide_next_at FROM playlists
			) WHERE due <= ? ORDER BY due, kind DESC LIMIT 1`, store.Time(l.clk.Now())).Scan(&id, &kind)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return time.Time{}, err
		}
		if kind == kindPlaylist {
			err = l.RefreshPlaylist(ctx, id)
		} else {
			err = l.RefreshGuide(ctx, id)
		}
		if err != nil && !errors.Is(err, ErrNotFound) { // deleted meanwhile: nothing to do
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

// refresh runs one refresh with its timeout, logs it and stores how it
// went. gen is the generation it started for: if a client changed the
// source or asked for a refresh meanwhile, that bumped it, and nothing is
// stored so the newer request stays due. How the refresh went is in the playlist's
// refresh state; the error returned is only about storing that.
func (l *Library) refresh(ctx context.Context, id, kind string, gen int, timeout, interval time.Duration, run func(context.Context) (count int, err error)) error {
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	n, err := run(rctx)
	if errors.Is(err, errSuperseded) {
		l.log.Info(kind+" refresh superseded by a newer request", "playlist", id)
		return nil
	}
	if err != nil {
		l.log.Warn(kind+" refresh failed", "playlist", id, "err", err) // err is redacted: egress errors carry scheme and host only
	} else {
		l.log.Info(kind+" refreshed", "playlist", id, countName[kind], n)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return l.record(ctx, id, kind, gen, interval, err)
}

// errSuperseded is a refresh whose generation moved while it ran: its data
// is not published, and the newer request runs next.
var errSuperseded = errors.New("superseded")

// stillDue fails with errSuperseded inside a publishing transaction when
// the refresh is no longer the one that is due.
func stillDue(ctx context.Context, tx *sql.Tx, id, kind string, gen int) error {
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM playlists WHERE id = ? AND `+kind+`_generation = ?`, id, gen).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return errSuperseded
	}
	return err
}

// countName labels what a refresh's count counts, in the log.
var countName = map[string]string{kindPlaylist: "new_channels", kindGuide: "programmes"}

// record stores the outcome of a refresh of generation gen.
func (l *Library) record(ctx context.Context, id, kind string, gen int, interval time.Duration, err error) error {
	now := l.clk.Now()
	if err == nil {
		_, dbErr := l.db.ExecContext(ctx, `UPDATE playlists SET `+kind+`_tried_at = ?1, `+kind+`_refreshed_at = ?1, `+kind+`_next_at = ?2, `+kind+`_error = NULL, `+kind+`_failures = 0
			WHERE id = ?3 AND `+kind+`_generation = ?4`, store.Time(now), store.Time(now.Add(interval)), id, gen)
		return dbErr
	}
	tx, dbErr := l.db.BeginTx(ctx, nil)
	if dbErr != nil {
		return dbErr
	}
	defer tx.Rollback()
	var failures int
	dbErr = tx.QueryRowContext(ctx, `UPDATE playlists SET `+kind+`_failures = `+kind+`_failures + 1, `+kind+`_error = ?
		WHERE id = ? AND `+kind+`_generation = ? RETURNING `+kind+`_failures`, err.Error(), id, gen).Scan(&failures)
	if errors.Is(dbErr, sql.ErrNoRows) {
		return nil
	}
	if dbErr != nil {
		return dbErr
	}
	if _, dbErr := tx.ExecContext(ctx, `UPDATE playlists SET `+kind+`_tried_at = ?, `+kind+`_next_at = ? WHERE id = ?`, store.Time(now), store.Time(retryAt(now, failures, interval)), id); dbErr != nil {
		return dbErr
	}
	return tx.Commit()
}

// RefreshPlaylist downloads a playlist and updates its channels.
func (l *Library) RefreshPlaylist(ctx context.Context, id string) error {
	l.refreshMu.Lock()
	defer l.refreshMu.Unlock()
	p, err := l.load(ctx, id)
	if err != nil {
		return err
	}
	return l.refresh(ctx, id, kindPlaylist, p.Playlist.Generation, playlistTimeout, l.cfg().Refresh.Playlists.Duration,
		func(ctx context.Context) (int, error) { return l.importPlaylist(ctx, p) })
}

// importPlaylist returns the number of new channels.
func (l *Library) importPlaylist(ctx context.Context, p Playlist) (int, error) {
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
	if err := stillDue(ctx, tx, p.ID, kindPlaylist, p.Playlist.Generation); err != nil {
		return 0, err
	}
	for i := range parsed.Entries {
		// Artwork is returned to clients as it is: never when it is one of
		// the secret source URLs.
		if e := &parsed.Entries[i]; e.Logo == e.URL || e.Logo == p.URL || e.Logo == p.EffectiveGuideURL() {
			e.Logo = ""
		}
	}
	added, err := syncChannels(ctx, tx, p.ID, parsed.Entries, l.clk.Now())
	if err != nil {
		return 0, err
	}
	// A new guide URL from the playlist, or new channels without programmes,
	// make the guide due now.
	guide := store.Null(parsed.GuideURL)
	if _, err := tx.ExecContext(ctx, `UPDATE playlists SET
		guide_next_at = CASE WHEN ?1 > 0 OR (guide_url IS NULL AND m3u_guide_url IS NOT ?2) THEN ?3 ELSE guide_next_at END,
		guide_generation = guide_generation + (?1 > 0 OR (guide_url IS NULL AND m3u_guide_url IS NOT ?2)),
		m3u_guide_url = ?2 WHERE id = ?4`, added, guide, store.Time(l.clk.Now()), p.ID); err != nil {
		return 0, err
	}
	return added, tx.Commit()
}

type existing struct {
	id, tvgID, name, url string
	gone                 bool
	claimed              bool
}

// matchPass is one round of channel matching.
type matchPass struct {
	needsTvgID bool // only entries and channels with a tvg-id take part
	usesName   bool // entries with a made-up "Channel N" name sit out
	key        func(tvgID, name, url string) string
}

// matchPasses go from the strictest match to the loosest, so a channel that
// matches on everything is never taken by a looser match first.
var matchPasses = []matchPass{
	{true, true, func(t, n, u string) string { return t + "\x00" + n + "\x00" + u }},
	{true, true, func(t, n, _ string) string { return t + "\x00" + n }},
	{true, false, func(t, _, _ string) string { return t }},
	{false, true, func(_, n, u string) string { return n + "\x00" + u }}, // same-named channels keep their own URL
	{false, true, func(_, n, _ string) string { return n }},
	{false, false, func(_, _, u string) string { return u }},
}

// syncChannels matches the playlist's entries to the stored channels so ids
// stay stable: by tvg-id, then name, then URL (spec §4). Ties go to the
// stored channel earliest in the playlist. Stored channels left over are
// marked gone; entries left over become new channels. Rows that didn't
// change aren't written.
func syncChannels(ctx context.Context, tx *sql.Tx, playlistID string, entries []m3u.Entry, now time.Time) (added int, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, coalesce(tvg_id, ''), name, stream_url, gone_at IS NOT NULL FROM channels WHERE playlist_id = ? ORDER BY position`, playlistID)
	old, err := store.Collect(rows, err, func(row store.Scanner) (*existing, error) {
		e := &existing{}
		return e, row.Scan(&e.id, &e.tvgID, &e.name, &e.url, &e.gone)
	})
	if err != nil {
		return 0, err
	}

	match := make([]*existing, len(entries))
	for _, pass := range matchPasses {
		index := map[string][]*existing{}
		for _, e := range old {
			if !e.claimed && (!pass.needsTvgID || e.tvgID != "") {
				k := pass.key(e.tvgID, e.name, e.url)
				index[k] = append(index[k], e)
			}
		}
		for i, en := range entries {
			if match[i] != nil || (pass.needsTvgID && en.TvgID == "") || (pass.usesName && en.NumberedName) {
				continue
			}
			k := pass.key(en.TvgID, en.Name, en.URL)
			cands := index[k]
			for len(cands) > 0 && cands[0].claimed {
				cands = cands[1:]
			}
			if len(cands) > 0 {
				cands[0].claimed = true
				match[i] = cands[0]
				cands = cands[1:]
			}
			index[k] = cands // claimed ones never need a second look: linear, not quadratic, in duplicates
		}
	}

	ts := store.Time(now)
	const fields = `position, name, number, group_title, logo, tvg_id, tvg_name, stream_url, user_agent, referrer`
	upd, err := tx.PrepareContext(ctx, `UPDATE channels SET (`+fields+`, gone_at, updated_at) = (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?)
		WHERE id = ? AND (gone_at IS NOT NULL OR (`+fields+`) IS NOT (?, ?, ?, ?, ?, ?, ?, ?, ?, ?))`)
	if err != nil {
		return 0, err
	}
	defer upd.Close()
	ins, err := tx.PrepareContext(ctx, `INSERT INTO channels (id, playlist_id, `+fields+`, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, err
	}
	defer ins.Close()
	for i, en := range entries {
		f := []any{i, en.Name, store.Null(en.Number), store.Null(en.Group), store.Null(en.Logo), store.Null(en.TvgID), store.Null(en.TvgName), en.URL, store.Null(en.UserAgent), store.Null(en.Referrer)}
		if m := match[i]; m != nil {
			args := append(append(append([]any{}, f...), ts, m.id), f...)
			_, err = upd.ExecContext(ctx, args...)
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

// RefreshGuide downloads a playlist's guide and replaces its programmes.
func (l *Library) RefreshGuide(ctx context.Context, id string) error {
	l.refreshMu.Lock() // one import at a time: guide_staging is shared
	defer l.refreshMu.Unlock()
	p, err := l.load(ctx, id)
	if err != nil {
		return err
	}
	interval := l.cfg().Refresh.Guide.Duration
	if p.EffectiveGuideURL() == "" {
		// Nothing to fetch: not an error, but look again with the next
		// playlist refresh, which may bring a url-tvg.
		_, err := l.db.ExecContext(ctx, `UPDATE playlists SET guide_next_at = ?, guide_error = NULL, guide_failures = 0 WHERE id = ? AND guide_generation = ?`,
			store.Time(l.clk.Now().Add(interval)), id, p.Guide.Generation)
		return err
	}
	return l.refresh(ctx, id, kindGuide, p.Guide.Generation, guideTimeout, interval,
		func(ctx context.Context) (int, error) { return l.importGuide(ctx, p) })
}

// guideMatch finds the playlist channels a guide channel belongs to: by
// tvg-id, else by display name against the channels' names.
type guideMatch struct {
	byTvgID map[string][]string
	byName  map[string][]string
	guide   map[string][]string // guide channel id → playlist channel ids (nil: none), as learned
}

func normName(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }

func (l *Library) newGuideMatch(ctx context.Context, playlistID string) (*guideMatch, error) {
	m := &guideMatch{byTvgID: map[string][]string{}, byName: map[string][]string{}, guide: map[string][]string{}}
	rows, err := l.db.QueryContext(ctx, `SELECT id, coalesce(tvg_id, ''), name, coalesce(tvg_name, '') FROM channels WHERE playlist_id = ? AND gone_at IS NULL`, playlistID)
	_, err = store.Collect(rows, err, func(row store.Scanner) (struct{}, error) {
		var id, tvg, name, tvgName string
		if err := row.Scan(&id, &tvg, &name, &tvgName); err != nil {
			return struct{}{}, err
		}
		if tvg != "" {
			m.byTvgID[strings.ToLower(tvg)] = append(m.byTvgID[strings.ToLower(tvg)], id)
			return struct{}{}, nil
		}
		// Only channels without a tvg-id are matched by name: a tvg-id the
		// guide doesn't know means no guide, not a guess.
		for _, n := range []string{name, tvgName} {
			if n = normName(n); n != "" {
				m.byName[n] = append(m.byName[n], id)
			}
		}
		return struct{}{}, nil
	})
	return m, err
}

// maxCachedGuideIDs bounds the lookup cache: a hostile guide could name
// millions of channels.
const maxCachedGuideIDs = 100_000

// lookup collects the playlist channels for a guide channel id and its
// display names: the tvg-id matches and every name match, without
// duplicates (an HD channel may match by tvg-id, its SD twin by name).
func (m *guideMatch) lookup(id string, names []string) []string {
	var ids []string
	add := func(more []string) {
		for _, c := range more {
			if !slices.Contains(ids, c) {
				ids = append(ids, c)
			}
		}
	}
	add(m.byTvgID[strings.ToLower(id)])
	for _, n := range append([]string{id}, names...) {
		add(m.byName[normName(n)])
	}
	return ids
}

func (m *guideMatch) channel(c xmltv.Channel) {
	m.remember(strings.ToLower(c.ID), m.lookup(c.ID, c.Names))
}

func (m *guideMatch) remember(key string, ids []string) {
	if _, ok := m.guide[key]; ok || len(m.guide) < maxCachedGuideIDs {
		m.guide[key] = ids
	}
}

// channels is cached per guide id, misses too: most programmes of a large
// guide belong to channels the playlist doesn't have.
func (m *guideMatch) channels(guideID string) []string {
	key := strings.ToLower(guideID)
	if ids, ok := m.guide[key]; ok {
		return ids
	}
	// A programme before (or without) its <channel>: tvg-id, or the id as a name.
	ids := m.lookup(guideID, nil)
	m.remember(key, ids)
	return ids
}

// importGuide returns the number of programmes stored.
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
	st := &stager{db: l.db, ctx: ctx, secret: p.EffectiveGuideURL()}
	parseErr := xmltv.Parse(body, xmltv.Handler{
		Channel: func(c xmltv.Channel) error { match.channel(c); return nil },
		Wanted:  func(c string) bool { return len(match.channels(c)) > 0 },
		Programme: func(pr xmltv.Programme) error {
			// Staged a little wider than kept, so a missing stop is taken
			// from the real next programme; swapGuide trims to the window.
			if pr.Start.After(to.Add(maxProgramme)) || pr.Start.Before(from.Add(-maxProgramme)) {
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
	return l.swapGuide(ctx, p.ID, p.Guide.Generation, now, from, to)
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
	db     *sql.DB
	ctx    context.Context
	secret string // the guide's URL: never returned as an image
	batch  [][]any
}

func (s *stager) add(channelID string, p xmltv.Programme) error {
	end := ""
	if !p.End.IsZero() {
		end = store.Time(p.End)
	}
	if p.Image == s.secret {
		p.Image = ""
	}
	s.batch = append(s.batch, []any{channelID, store.Time(p.Start), end, p.Title, store.Null(p.Subtitle), store.Null(p.Description),
		store.Null(p.Episode), store.Null(p.Category), store.Null(p.Image)})
	if len(s.batch) >= stagingBatch {
		return s.flush()
	}
	return nil
}

func (s *stager) flush() error {
	if len(s.batch) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(s.ctx, nil)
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

// swapGuide fills missing end times from the next programme, trims the
// staged programmes to [from, to], then replaces the playlist's current and
// future programmes with them. A programme already on the list takes the
// new times and details (an on-air show that overruns); past programmes the
// new guide no longer lists stay for their day, unless it has something else
// then: a show that was late would be there twice.
func (l *Library) swapGuide(ctx context.Context, playlistID string, gen int, now, from, to time.Time) (int, error) {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err := stillDue(ctx, tx, playlistID, kindGuide, gen); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE guide_staging SET end = coalesce((SELECT min(n.start) FROM guide_staging n
		WHERE n.channel_id = guide_staging.channel_id AND n.start > guide_staging.start), '') WHERE end = ''`); err != nil {
		return 0, err
	}
	// strftime writes the stored layout (store.Time), so the text comparison holds.
	if _, err := tx.ExecContext(ctx, `DELETE FROM guide_staging WHERE end = '' OR end <= start OR start > ? OR end < ?
		OR end > strftime('%Y-%m-%dT%H:%M:%fZ', start, ?)`,
		store.Time(to), store.Time(from), fmt.Sprintf("+%d seconds", int(maxProgramme.Seconds()))); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM programmes WHERE end > ? AND channel_id IN (SELECT id FROM channels WHERE playlist_id = ?)`,
		store.Time(now), playlistID); err != nil {
		return 0, err
	}
	// A few minutes are only two guides that round differently.
	if _, err := tx.ExecContext(ctx, `DELETE FROM programmes WHERE channel_id IN (SELECT id FROM channels WHERE playlist_id = ?)
		AND EXISTS (SELECT 1 FROM guide_staging g WHERE g.channel_id = programmes.channel_id
			AND (g.start <= programmes.start AND g.end >= programmes.end
				OR g.start < strftime('%Y-%m-%dT%H:%M:%fZ', programmes.end, '-5 minutes')
				AND g.end > strftime('%Y-%m-%dT%H:%M:%fZ', programmes.start, '+5 minutes')))`, playlistID); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO programmes SELECT * FROM guide_staging WHERE true
		ON CONFLICT (channel_id, start, title) DO UPDATE SET end = excluded.end, subtitle = excluded.subtitle,
		description = excluded.description, episode = excluded.episode, category = excluded.category, image = excluded.image`)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM guide_staging`); err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	l.guides.Add(1)
	return int(n), nil
}

// GuideChanges goes up with every new guide, so that callers can tell when
// to look again.
func (l *Library) GuideChanges() uint64 { return l.guides.Load() }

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
