package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"fibre-recorder/internal/finalize"
	"fibre-recorder/internal/recorder"
	"fibre-recorder/internal/store"
)

// Status is where a recording is in its life (spec §5).
type Status string

const (
	StatusScheduled  Status = "scheduled"
	StatusRecording  Status = "recording"
	StatusFinalizing Status = "finalizing"
	StatusCompleted  Status = "completed"
	StatusPartial    Status = "partial"
	StatusFailed     Status = "failed"
	StatusCancelled  Status = "cancelled"
)

// Statuses are all there are.
var Statuses = []Status{StatusScheduled, StatusRecording, StatusFinalizing, StatusCompleted, StatusPartial, StatusFailed, StatusCancelled}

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

// Recording is a recording, from when it's booked until it's deleted.
type Recording struct {
	ID          string
	Origin      Origin
	Title       string
	ChannelID   string // empty once the playlist is deleted
	ChannelName string
	Programme   *Programme
	FollowGuide bool
	GuideStart  time.Time // where the guide last had the programme
	// Start and End are what is to be recorded, without padding.
	Start, End                  time.Time
	PaddingBefore, PaddingAfter time.Duration
	AskedAt                     time.Time // padding never starts before this
	// EffectiveStart and EffectiveEnd have the padding, less what
	// neighbours need of it.
	EffectiveStart, EffectiveEnd time.Time
	Waiting                      bool // it was time to start, but others were in the way
	StoppedAt                    time.Time
	Status                       Status
	Outcome                      recorder.Outcome // what Status becomes once it's finalized
	Reasons                      []recorder.Reason
	ApplePlayable                bool
	Duration                     time.Duration
	Bytes                        int64
	Tracks                       []recorder.Track
	Parts                        []finalize.Part // none until it's finalized
	Dir                          string          // relative to the recordings folder
	Open                         bool            // there's something left to do
	StartedAt, FinishedAt        time.Time
	CreatedAt, UpdatedAt         time.Time

	// Of the channel's playlist: its id, and how many streams it allows at
	// once (0: any number).
	playlist string
	limit    int
	// rival is who took some of the padding away (plan).
	rival string

	stored []any // the columns as they are in the database
}

// PlaybackAvailable reports whether there is something to play.
func (r *Recording) PlaybackAvailable() bool {
	return len(r.Tracks) > 0 && r.Status != StatusFailed && r.Status != StatusCancelled
}

// Event is something that happened to a recording.
type Event struct {
	At     time.Time
	Kind   recorder.EventKind
	Detail json.RawMessage
}

// columns are what changes over time, in the order of values and scan.
const columns = `title, channel_id, follow_guide, guide_start, start_at, end_at, padding_before, padding_after, asked_at,
	effective_start, effective_end, waiting, stopped_at, status, outcome, reasons, apple_playable,
	duration_ms, bytes, tracks, parts, dir, open, started_at, finished_at`

var columnNames = strings.FieldsFunc(columns, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })

func (r *Recording) values() []any {
	return []any{r.Title, store.Null(r.ChannelID), r.FollowGuide, when(r.GuideStart), when(r.Start), when(r.End),
		int64(r.PaddingBefore / time.Second), int64(r.PaddingAfter / time.Second), when(r.AskedAt),
		when(r.EffectiveStart), when(r.EffectiveEnd), r.Waiting, when(r.StoppedAt), string(r.Status), string(r.Outcome),
		list(r.Reasons), r.ApplePlayable, r.Duration.Milliseconds(), r.Bytes,
		list(r.Tracks), list(r.Parts), r.Dir, r.Open, when(r.StartedAt), when(r.FinishedAt)}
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
	coalesce((SELECT playlist_id FROM channels WHERE id = r.channel_id), ''),
	coalesce((SELECT connection_limit FROM channels c JOIN playlists p ON p.id = c.playlist_id WHERE c.id = r.channel_id), 0)
	FROM recordings r `

func scan(row store.Scanner) (*Recording, error) {
	r := &Recording{}
	var channel sql.NullString
	var before, after, millis int64
	err := row.Scan(&r.ID, &r.Origin, &r.ChannelName, parsed{&r.Programme}, moment{&r.CreatedAt}, moment{&r.UpdatedAt},
		&r.Title, &channel, &r.FollowGuide, moment{&r.GuideStart}, moment{&r.Start}, moment{&r.End}, &before, &after, moment{&r.AskedAt},
		moment{&r.EffectiveStart}, moment{&r.EffectiveEnd}, &r.Waiting, moment{&r.StoppedAt}, &r.Status, &r.Outcome, parsed{&r.Reasons},
		&r.ApplePlayable, &millis, &r.Bytes, parsed{&r.Tracks}, parsed{&r.Parts}, &r.Dir, &r.Open,
		moment{&r.StartedAt}, moment{&r.FinishedAt}, &r.playlist, &r.limit)
	if err != nil {
		return nil, err
	}
	r.ChannelID = channel.String
	r.PaddingBefore, r.PaddingAfter = time.Duration(before)*time.Second, time.Duration(after)*time.Second
	r.Duration = time.Duration(millis) * time.Millisecond
	r.stored = r.values()
	return r, nil
}

// querier is a *sql.DB or *sql.Tx.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func load(ctx context.Context, q querier, id string) (*Recording, error) {
	r, err := scan(q.QueryRowContext(ctx, selectRecording+`WHERE r.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

// find returns the recordings that match where, which can have an order and a
// limit.
func find(ctx context.Context, q querier, where string, args ...any) ([]*Recording, error) {
	rows, err := q.QueryContext(ctx, selectRecording+where, args...)
	return store.Collect(rows, err, scan)
}

// findOpen returns the recordings with something left to do.
func findOpen(ctx context.Context, q querier) ([]*Recording, error) {
	return find(ctx, q, `WHERE open = 1 ORDER BY id`)
}

func insert(ctx context.Context, tx *sql.Tx, r *Recording) error {
	var programme any
	if r.Programme != nil {
		programme = document(r.Programme)
	}
	r.stored = r.values()
	_, err := tx.ExecContext(ctx, `INSERT INTO recordings (id, origin, channel_name, programme, created_at, updated_at, `+columns+`)
		VALUES (?`+strings.Repeat(", ?", 5+len(r.stored))+`)`,
		append([]any{r.ID, string(r.Origin), r.ChannelName, programme, when(r.CreatedAt), when(r.UpdatedAt)}, r.stored...)...)
	return err
}

// save writes r if anything has changed since it was read in this
// transaction.
func save(ctx context.Context, tx *sql.Tx, r *Recording, now time.Time) error {
	v := r.values()
	set, args := `updated_at = ?`, []any{when(now)}
	for i, name := range columnNames { // an index is written even if its column stays the same
		if v[i] != r.stored[i] {
			set += `, ` + name + ` = ?`
			args = append(args, v[i])
		}
	}
	if len(args) == 1 {
		return nil
	}
	r.stored, r.UpdatedAt = v, now
	_, err := tx.ExecContext(ctx, `UPDATE recordings SET `+set+` WHERE id = ?`, append(args, r.ID)...)
	return err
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
