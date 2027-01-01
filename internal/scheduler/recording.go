package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/ralph/fibre-recorder/internal/auth"
	"github.com/ralph/fibre-recorder/internal/finalize"
	"github.com/ralph/fibre-recorder/internal/recorder"
	"github.com/ralph/fibre-recorder/internal/store"
)

// Origin is how a recording was booked.
type Origin string

const (
	FromProgramme Origin = "programme"
	Manual        Origin = "manual"
	Now           Origin = "now"
)

// Reasons the scheduler adds to the recorder's.
const (
	// Missed is a recording whose time passed while the recorder was down.
	Missed recorder.Reason = "missed"
	// Conflict is one that had to wait for others.
	Conflict recorder.Reason = "conflict"
)

// Events the scheduler adds to the recorder's.
const (
	EventScheduled      recorder.EventKind = "scheduled"       // no_guide
	EventChanged        recorder.EventKind = "changed"         // by the user
	EventMovedByGuide   recorder.EventKind = "moved_by_guide"  // from, to
	EventGuideAmbiguous recorder.EventKind = "guide_ambiguous" // it's not clear which programme it is now
	EventConflict       recorder.EventKind = "conflict"        // recordings
	EventLateStart      recorder.EventKind = "late_start"      // seconds
	EventStopped        recorder.EventKind = "stopped"         // by the user
	EventCancelled      recorder.EventKind = "cancelled"
	EventMP4Pending     recorder.EventKind = "mp4_pending" // reason
	EventFinished       recorder.EventKind = "finished"
	EventFailed         recorder.EventKind = "failed"
)

// Programme is the guide's entry when the recording was booked.
type Programme struct {
	finalize.Programme
	Category string `json:"category,omitempty"`
	Image    string `json:"image,omitempty"`
}

// storedProgramme is the programme column.
type storedProgramme struct {
	*Programme
	Told told `json:"told,omitzero"`
}

// Recording is a recording, from when it's booked until it's deleted.
type Recording struct {
	ID          string
	Origin      Origin
	Title       string
	ChannelID   string // empty once the playlist is deleted
	ChannelName string
	Programme   *Programme
	Told        told // what tells the programme apart
	FollowGuide bool
	ByHand      bool      // somebody has booked it, not only a series
	GuideStart  time.Time // where the guide last had the programme
	// Start and End are what is to be recorded, without padding.
	Start, End                  time.Time
	PaddingBefore, PaddingAfter time.Duration
	AskedAt                     time.Time // padding never starts before this
	// EffectiveStart and EffectiveEnd have the padding, less what
	// neighbours need of it.
	EffectiveStart, EffectiveEnd time.Time
	State                        State
	Waited                       bool             // others were in the way when it was time to start
	StoppedAt                    time.Time        // by the user
	Outcome                      recorder.Outcome // empty until that's known
	Reasons                      []recorder.Reason
	ApplePlayable                bool
	Duration                     time.Duration
	Bytes                        int64
	Tracks                       []recorder.Track
	Parts                        []finalize.Part // none until they're made
	PendingReason                string          // why they can't be made yet: "no_space" or "error"
	Dir                          string          // relative to the recordings folder
	StartedAt, FinishedAt        time.Time
	CreatedAt, UpdatedAt         time.Time

	// Phase tells more about the state: whether it's waiting for a place,
	// or how the stream is doing. It isn't stored.
	Phase recorder.Phase

	// People are those whose recording it is; view leaves only those that
	// the client may know of. Mine is whether the client is among them.
	People []auth.Person
	Mine   bool
	// Series are those it was recorded for; view leaves only the client's.
	Series []SeriesOf
	// shared is whether there are others, and the client can't decide
	// alone. Both are set by view.
	shared bool

	// Of the channel's playlist: its id, the address it's from, and how many
	// streams that allows at once (0: any number).
	playlist, source string
	limit            int
	// rival is who took some of the padding away (plan).
	rival string

	stored []any // the columns as they are in the database
}

// SeriesOf is a series that a recording is for.
type SeriesOf struct {
	ID     string   `json:"id"`
	Title  string   `json:"title"`
	People []string `json:"people"`
}

// Event is something that happened to a recording.
type Event struct {
	At     time.Time
	Kind   recorder.EventKind
	Detail json.RawMessage
}

// columns are what changes over time, in the order of values and scan.
const columns = `title, channel_id, follow_guide, guide_start, start_at, end_at, padding_before, padding_after, asked_at,
	effective_start, effective_end, state, waited, stopped_at, outcome, reasons, apple_playable,
	duration_ms, bytes, tracks, parts, pending_reason, dir, started_at, finished_at, status`

var columnNames = strings.FieldsFunc(columns, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })

// progressColumns are a capture's progress: a change to them alone isn't an
// event (decision 48).
var progressColumns = []string{"duration_ms", "bytes"}

func (r *Recording) values() []any {
	return []any{r.Title, store.Null(r.ChannelID), r.FollowGuide, when(r.GuideStart), when(r.Start), when(r.End),
		int64(r.PaddingBefore / time.Second), int64(r.PaddingAfter / time.Second), when(r.AskedAt),
		when(r.EffectiveStart), when(r.EffectiveEnd), string(r.State), r.Waited, when(r.StoppedAt), string(r.Outcome),
		list(r.Reasons), r.ApplePlayable, r.Duration.Milliseconds(), r.Bytes,
		list(r.Tracks), list(r.Parts), r.PendingReason, r.Dir, when(r.StartedAt), when(r.FinishedAt), string(r.Status())}
}

// when is t for a column, or NULL.
func when(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return store.Time(t)
}

// list is v as JSON, [] if there is nothing in it.
func list[T any](v []T) any {
	if len(v) == 0 {
		return "[]"
	}
	return document(v)
}

func document(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only our own types get here
	}
	return string(b)
}

// moment reads a time column.
type moment struct{ t *time.Time }

func (m moment) Scan(v any) (err error) {
	*m.t = time.Time{}
	if v == nil {
		return nil
	}
	s, ok := v.(string)
	if !ok {
		return fmt.Errorf("a time is stored as %T", v)
	}
	*m.t, err = store.ParseTime(s)
	return err
}

// parsed reads a JSON column.
type parsed struct{ v any }

func (p parsed) Scan(v any) error {
	if v == nil {
		return nil
	}
	s, ok := v.(string)
	if !ok {
		return fmt.Errorf("JSON is stored as %T", v)
	}
	return json.Unmarshal([]byte(s), p.v)
}

const selectRecording = `SELECT id, origin, channel_name, programme, created_at, updated_at, ` + columns + `,
	(SELECT json_group_array(json_object('id', id, 'name', name)) FROM
		(SELECT p.id, p.name FROM recording_people w JOIN people p ON p.id = w.person_id WHERE w.recording_id = r.id ORDER BY p.id)),
	EXISTS (SELECT 1 FROM recording_people WHERE recording_id = r.id AND by_hand),
	(SELECT json_group_array(json_object('id', id, 'title', title, 'people', json(people))) FROM
		(SELECT s.id, s.title, (SELECT json_group_array(person_id) FROM series_people WHERE series_id = s.id) AS people
			FROM series s WHERE s.id IN (SELECT series_id FROM series_episodes WHERE recording_id = r.id) ORDER BY s.id)),
	coalesce(c.playlist_id, ''), ` + sourceColumns + `
	FROM recordings r LEFT JOIN (SELECT id AS channel, playlist_id FROM channels) c ON c.channel = r.channel_id `

// sourceColumns are the source and the limit of a channel c. Playlists can
// come to the same address one after the other: it's the same subscription,
// and the first of them stands for it, as the address is a secret. If they
// say different limits, the lowest is safe.
const sourceColumns = `
	coalesce((SELECT min(q.id) FROM playlists p JOIN playlists q ON q.url = p.url WHERE p.id = c.playlist_id), ''),
	coalesce((SELECT min(q.connection_limit) FROM playlists p JOIN playlists q ON q.url = p.url WHERE p.id = c.playlist_id), 0)`

func scan(row store.Scanner) (*Recording, error) {
	r := &Recording{}
	var programme storedProgramme
	var channel sql.NullString
	var before, after, millis int64
	err := row.Scan(&r.ID, &r.Origin, &r.ChannelName, parsed{&programme}, moment{&r.CreatedAt}, moment{&r.UpdatedAt},
		&r.Title, &channel, &r.FollowGuide, moment{&r.GuideStart}, moment{&r.Start}, moment{&r.End}, &before, &after, moment{&r.AskedAt},
		moment{&r.EffectiveStart}, moment{&r.EffectiveEnd}, &r.State, &r.Waited, moment{&r.StoppedAt}, &r.Outcome, parsed{&r.Reasons},
		&r.ApplePlayable, &millis, &r.Bytes, parsed{&r.Tracks}, parsed{&r.Parts}, &r.PendingReason, &r.Dir,
		moment{&r.StartedAt}, moment{&r.FinishedAt}, new(string), parsed{&r.People}, &r.ByHand, parsed{&r.Series}, &r.playlist, &r.source, &r.limit)
	if err != nil {
		return nil, err
	}
	r.Programme, r.Told = programme.Programme, programme.Told
	r.ChannelID = channel.String
	r.PaddingBefore, r.PaddingAfter = time.Duration(before)*time.Second, time.Duration(after)*time.Second
	r.Duration = time.Duration(millis) * time.Millisecond
	r.stored = r.values()
	return r, nil
}

// querier is a *sql.DB or *sql.Tx.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// load returns a recording as it is now.
func load(ctx context.Context, q querier, now time.Time, id string) (*Recording, error) {
	rs, err := find(ctx, q, now, `WHERE r.id = ?`, id)
	if err == nil && len(rs) == 0 {
		err = ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return rs[0], nil
}

// find returns the recordings that match where, which can have an order and a
// limit, as they are now.
func find(ctx context.Context, q querier, now time.Time, where string, args ...any) ([]*Recording, error) {
	rows, err := q.QueryContext(ctx, selectRecording+where, args...)
	rs, err := store.Collect(rows, err, scan)
	for _, r := range rs {
		r.lapse(now)
	}
	return rs, err
}

// findOpen returns the recordings with something left to do.
func findOpen(ctx context.Context, q querier, now time.Time) ([]*Recording, error) {
	return find(ctx, q, now, `WHERE state <> 'done' ORDER BY id`)
}

func insert(ctx context.Context, tx *sql.Tx, r *Recording) error {
	var programme any
	if r.Programme != nil {
		programme = document(storedProgramme{r.Programme, r.Told})
	}
	r.stored = r.values()
	_, err := tx.ExecContext(ctx, `INSERT INTO recordings (id, origin, channel_name, programme, created_at, updated_at, `+columns+`)
		VALUES (?`+strings.Repeat(", ?", 5+len(r.stored))+`)`,
		append([]any{r.ID, string(r.Origin), r.ChannelName, programme, when(r.CreatedAt), when(r.UpdatedAt)}, r.stored...)...)
	if err != nil {
		return err
	}
	return touch(ctx, tx, r.ID)
}

// save writes r if anything has changed since it was read in this
// transaction.
func save(ctx context.Context, tx *sql.Tx, r *Recording, now time.Time) error {
	v := r.values()
	set, args := `updated_at = ?`, []any{when(now)}
	seen, moved := false, false        // by clients, on the event channel; as a series shows it
	for i, name := range columnNames { // an index is written even if its column stays the same
		if v[i] != r.stored[i] {
			set += `, ` + name + ` = ?`
			args = append(args, v[i])
			seen = seen || !slices.Contains(progressColumns, name)
			moved = moved || name == "state" || name == "start_at"
		}
	}
	if len(args) == 1 {
		return nil
	}
	r.stored, r.UpdatedAt = v, now
	if _, err := tx.ExecContext(ctx, `UPDATE recordings SET `+set+` WHERE id = ?`, append(args, r.ID)...); err != nil || !seen {
		return err
	}
	if moved {
		return touchBooking(ctx, tx, r.ID)
	}
	return touch(ctx, tx, r.ID)
}

// maxEvents is how many events a recording keeps. A stream that breaks all
// night would fill the list with the same thing over and over.
const maxEvents = 500

func addEvent(ctx context.Context, tx *sql.Tx, id string, at time.Time, kind recorder.EventKind, detail map[string]any) error {
	var d any
	if len(detail) > 0 {
		d = document(detail)
	}
	capped := true
	switch kind { // how it ended is always told
	case EventStopped, EventCancelled, EventMP4Pending, EventFinished, EventFailed:
		capped = false
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO recording_events (recording_id, at, kind, detail) SELECT ?1, ?2, ?3, ?4
		WHERE NOT ?5 OR (SELECT count(*) FROM recording_events WHERE recording_id = ?1) < ?6`, id, when(at), string(kind), d, capped, maxEvents)
	return err
}
