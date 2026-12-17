package scheduler

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"fibre-recorder/internal/auth"
	"fibre-recorder/internal/finalize"
	"fibre-recorder/internal/recorder"
	"fibre-recorder/internal/store"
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

// Kinds of events that clients see, besides the recorder's. The stream has
// kinds of its own (events.go).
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
	// shared is whether there are others, and the client can't decide
	// alone. Both are set by view.
	shared bool

	// Of the events:
	people    []string // the ids of those whose recording it is
	ambiguous bool     // the guide had the programme twice when it was last looked at
	told      int      // how many events clients see

	// Of the channel's playlist: its id, the address it's from, and how many
	// streams that allows at once (0: any number). Set by enrich.
	playlist, source string
	limit            int
	// rival is who took some of the padding away (plan).
	rival string
}

// clone is a copy that can be changed without changing r.
func (r *Recording) clone() *Recording {
	c := *r
	c.Reasons, c.Tracks, c.Parts = slices.Clone(r.Reasons), slices.Clone(r.Tracks), slices.Clone(r.Parts)
	c.People, c.people = slices.Clone(r.People), slices.Clone(r.people)
	return &c
}

// Event is something that clients see of what happened to a recording.
type Event struct {
	At     time.Time
	Kind   recorder.EventKind
	Detail json.RawMessage
}

// sourceColumns are the source and the limit of a channel c. Playlists can
// come to the same address one after the other: it's the same subscription,
// and the first of them stands for it, as the address is a secret. If they
// say different limits, the lowest is safe.
const sourceColumns = `
	coalesce((SELECT min(q.id) FROM playlists p JOIN playlists q ON q.url = p.url WHERE p.id = c.playlist_id), ''),
	coalesce((SELECT min(q.connection_limit) FROM playlists p JOIN playlists q ON q.url = p.url WHERE p.id = c.playlist_id), 0)`

// enrich adds to recordings what the library and the people know: their
// channel's playlist, and with names, who they are. A recording whose
// playlist is deleted has no channel any more.
func (s *Scheduler) enrich(ctx context.Context, rs []*Recording, names bool) error {
	if len(rs) == 0 {
		return nil
	}
	type source struct {
		playlist, source string
		limit            int
	}
	channels := map[string]source{}
	var ids []any
	for _, r := range rs {
		if r.ChannelID != "" {
			ids = append(ids, r.ChannelID)
		}
	}
	if len(ids) > 0 {
		rows, err := s.DB.QueryContext(ctx, `SELECT c.id, c.playlist_id, `+sourceColumns+` FROM channels c WHERE c.id IN (?`+strings.Repeat(`, ?`, len(ids)-1)+`)`, ids...)
		if _, err := store.Collect(rows, err, func(row store.Scanner) (struct{}, error) {
			var id string
			var c source
			err := row.Scan(&id, &c.playlist, &c.source, &c.limit)
			channels[id] = c
			return struct{}{}, err
		}); err != nil {
			return err
		}
	}
	who := map[string]string{}
	if names {
		var ids []any
		for _, r := range rs {
			for _, p := range r.people {
				ids = append(ids, p)
			}
		}
		if len(ids) > 0 {
			rows, err := s.DB.QueryContext(ctx, `SELECT id, name FROM people WHERE id IN (?`+strings.Repeat(`, ?`, len(ids)-1)+`)`, ids...)
			if _, err := store.Collect(rows, err, func(row store.Scanner) (struct{}, error) {
				var id, name string
				err := row.Scan(&id, &name)
				who[id] = name
				return struct{}{}, err
			}); err != nil {
				return err
			}
		}
	}
	for _, r := range rs {
		c, ok := channels[r.ChannelID]
		if !ok {
			r.ChannelID = ""
		}
		r.playlist, r.source, r.limit = c.playlist, c.source, c.limit
		if names {
			r.People = r.People[:0]
			for _, p := range slices.Sorted(slices.Values(r.people)) {
				r.People = append(r.People, auth.Person{ID: p, Name: who[p]})
			}
		}
	}
	return nil
}
