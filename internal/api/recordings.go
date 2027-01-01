package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/ralph/fibre-recorder/internal/auth"
	"github.com/ralph/fibre-recorder/internal/finalize"
	"github.com/ralph/fibre-recorder/internal/recorder"
	"github.com/ralph/fibre-recorder/internal/scheduler"
)

type recordingJSON struct {
	ID                string               `json:"id"`
	Origin            scheduler.Origin     `json:"origin"`
	Mine              bool                 `json:"mine"`
	People            []auth.Person        `json:"people"`
	Title             string               `json:"title"`
	ChannelID         string               `json:"channel_id,omitempty"`
	ChannelName       string               `json:"channel_name"`
	Programme         *scheduler.Programme `json:"programme,omitempty"`
	Series            []seriesOfJSON       `json:"series"`
	FollowGuide       bool                 `json:"follow_guide"`
	StartAt           time.Time            `json:"start_at"`
	EndAt             time.Time            `json:"end_at"`
	PaddingBefore     int                  `json:"padding_before_seconds"`
	PaddingAfter      int                  `json:"padding_after_seconds"`
	EffectiveStart    time.Time            `json:"effective_start"`
	EffectiveEnd      time.Time            `json:"effective_end"`
	Status            scheduler.Status     `json:"status"`
	Phase             recorder.Phase       `json:"phase,omitempty"`
	Actions           []scheduler.Action   `json:"actions"`
	Reasons           []recorder.Reason    `json:"reasons,omitempty"`
	StoppedAt         time.Time            `json:"stopped_at,omitzero"`
	PlaybackAvailable bool                 `json:"playback_available"`
	ApplePlayable     bool                 `json:"apple_playable"`
	DurationSeconds   float64              `json:"duration_seconds"`
	Bytes             int64                `json:"bytes"`
	Tracks            []trackJSON          `json:"tracks,omitempty"`
	VideoFile         *videoFileJSON       `json:"video_file,omitempty"`
	StartedAt         time.Time            `json:"started_at,omitzero"`
	FinishedAt        time.Time            `json:"finished_at,omitzero"`
	CreatedAt         time.Time            `json:"created_at"`
	UpdatedAt         time.Time            `json:"updated_at"`
}

// seriesOfJSON is a series that a recording is for.
type seriesOfJSON struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// videoFileJSON is how far the files are that outlive the recording.
type videoFileJSON struct {
	State  scheduler.FileState `json:"state"`
	Reason string              `json:"reason,omitempty"`
}

// recordingDetailJSON is one recording on its own.
type recordingDetailJSON struct {
	recordingJSON
	Parts  []partJSON  `json:"parts"`
	Events []eventJSON `json:"events"`
}

type trackJSON struct {
	Type       string `json:"type"`
	Codec      string `json:"codec"`
	Profile    string `json:"profile,omitempty"`
	Language   string `json:"language,omitempty"`
	Width      int    `json:"width,omitempty"`
	Height     int    `json:"height,omitempty"`
	SampleRate int    `json:"sample_rate,omitempty"`
	Channels   int    `json:"channels,omitempty"`
}

type partJSON struct {
	File            string          `json:"file"`
	StartedAt       time.Time       `json:"started_at"`
	DurationSeconds float64         `json:"duration_seconds"`
	Bytes           int64           `json:"bytes"`
	Tracks          []trackJSON     `json:"tracks"`
	Subtitles       []subtitlesJSON `json:"subtitles"`
}

type subtitlesJSON struct {
	File     string `json:"file"`
	Name     string `json:"name,omitempty"`
	Language string `json:"language,omitempty"`
	Forced   bool   `json:"forced"`
}

type eventJSON struct {
	At     time.Time          `json:"at"`
	Kind   recorder.EventKind `json:"kind"`
	Detail json.RawMessage    `json:"detail,omitempty"`
}

func toRecordingJSON(r *scheduler.Recording) recordingJSON {
	var file *videoFileJSON
	if state := r.Files(); state != "" {
		file = &videoFileJSON{state, r.PendingReason}
	}
	of := make([]seriesOfJSON, len(r.Series))
	for i, s := range r.Series {
		of[i] = seriesOfJSON{s.ID, s.Title}
	}
	return recordingJSON{
		ID: r.ID, Origin: r.Origin, Mine: r.Mine, People: r.People, Title: r.Title, ChannelID: r.ChannelID, ChannelName: r.ChannelName, Programme: r.Programme,
		Series: of, FollowGuide: r.FollowGuide, StartAt: r.Start, EndAt: r.End,
		PaddingBefore: int(r.PaddingBefore / time.Second), PaddingAfter: int(r.PaddingAfter / time.Second),
		EffectiveStart: r.EffectiveStart, EffectiveEnd: r.EffectiveEnd, Status: r.Status(), Phase: r.Phase, Actions: r.Actions(), Reasons: r.Reasons, StoppedAt: r.StoppedAt,
		PlaybackAvailable: r.PlaybackAvailable(), ApplePlayable: r.ApplePlayable, DurationSeconds: r.Duration.Seconds(), Bytes: r.Bytes,
		Tracks: toTracksJSON(r.Tracks), VideoFile: file, StartedAt: r.StartedAt, FinishedAt: r.FinishedAt, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

func toTracksJSON(tracks []recorder.Track) []trackJSON {
	out := make([]trackJSON, len(tracks))
	for i, t := range tracks {
		out[i] = trackJSON{Type: t.Type, Codec: t.Codec, Profile: t.Profile, Language: t.Language,
			Width: t.Width, Height: t.Height, SampleRate: t.SampleRate, Channels: t.Channels}
	}
	return out
}

func toPartsJSON(parts []finalize.Part) []partJSON {
	out := make([]partJSON, len(parts))
	for i, p := range parts {
		out[i] = partJSON{File: p.File, StartedAt: p.StartedAt, DurationSeconds: p.Seconds, Bytes: p.Bytes, Tracks: toTracksJSON(p.Tracks), Subtitles: make([]subtitlesJSON, len(p.Subtitles))}
		for j, s := range p.Subtitles {
			out[i].Subtitles[j] = subtitlesJSON{s.File, s.Name, s.Language, s.Forced}
		}
	}
	return out
}

// recordingError answers for the scheduler's errors.
func (s *server) recordingError(w http.ResponseWriter, r *http.Request, err error) {
	var conflict *scheduler.ConflictError
	switch {
	case errors.As(err, &conflict):
		type other struct {
			ID             string           `json:"id"`
			Title          string           `json:"title"`
			ChannelName    string           `json:"channel_name"`
			EffectiveStart time.Time        `json:"effective_start"`
			EffectiveEnd   time.Time        `json:"effective_end"`
			Status         scheduler.Status `json:"status"`
		}
		others := make([]other, len(conflict.Recordings))
		for i, o := range conflict.Recordings {
			others[i] = other{o.ID, o.Title, o.ChannelName, o.EffectiveStart, o.EffectiveEnd, o.Status()}
		}
		problemWith(w, http.StatusConflict, codeConflict, err.Error(), map[string]any{"recordings": others, "others": conflict.Others})
	case errors.Is(err, scheduler.ErrNotFound):
		problem(w, http.StatusNotFound, codeNotFound, "no such recording")
	case errors.Is(err, scheduler.ErrNoSeries):
		problem(w, http.StatusNotFound, codeNotFound, "no such series")
	case errors.Is(err, scheduler.ErrNoChannel), errors.Is(err, scheduler.ErrNoProgramme):
		problem(w, http.StatusNotFound, codeNotFound, err.Error())
	case errors.Is(err, scheduler.ErrInvalid):
		problem(w, http.StatusBadRequest, codeInvalidRequest, err.Error())
	case errors.Is(err, scheduler.ErrState):
		problem(w, http.StatusConflict, codeInvalidState, err.Error())
	case errors.Is(err, scheduler.ErrKeyReused):
		problem(w, http.StatusConflict, codeKeyReused, err.Error())
	case errors.Is(err, scheduler.ErrTooMany), errors.Is(err, scheduler.ErrTooManySeries):
		problem(w, http.StatusConflict, codeLimitReached, err.Error())
	default:
		s.internalError(w, r, err)
	}
}

// secondsIn reads a number of seconds that can be absent. What is far out of
// range stays out of range, instead of wrapping around.
func secondsIn[N int64 | float64](n *N) *time.Duration {
	if n == nil {
		return nil
	}
	const most = 1001 * time.Hour / time.Second // more than anything allows
	d := time.Duration(min(max(*n, -1), N(most)) * N(time.Second))
	return &d
}

func (s *server) addRecording(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ChannelID string `json:"channel_id"`
		Title     string `json:"title"`
		Programme *struct {
			Start time.Time `json:"start"`
			Title string    `json:"title"`
		} `json:"programme"`
		StartAt       time.Time `json:"start_at"`
		EndAt         time.Time `json:"end_at"`
		Now           bool      `json:"now"`
		Duration      *int64    `json:"duration_seconds"`
		FollowGuide   *bool     `json:"follow_guide"`
		PaddingBefore *int64    `json:"padding_before_seconds"`
		PaddingAfter  *int64    `json:"padding_after_seconds"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	req := scheduler.Request{ChannelID: in.ChannelID, Title: in.Title, Start: in.StartAt, End: in.EndAt, Now: in.Now,
		FollowGuide: in.FollowGuide, PaddingBefore: secondsIn(in.PaddingBefore), PaddingAfter: secondsIn(in.PaddingAfter)}
	if in.Programme != nil {
		req.Programme = &scheduler.ProgrammeRef{Start: in.Programme.Start, Title: in.Programme.Title}
	}
	if in.Duration != nil {
		if *in.Duration <= 0 {
			problem(w, http.StatusBadRequest, codeInvalidRequest, "duration_seconds must be positive")
			return
		}
		req.Duration = *secondsIn(in.Duration)
	}
	rec, created, err := s.Recordings.Create(r.Context(), by(r), req, r.Header.Get("Idempotency-Key"))
	if err != nil {
		s.recordingError(w, r, err)
		return
	}
	status := http.StatusOK // it was there already
	if created {
		status = http.StatusCreated
		w.Header().Set("Location", "/api/v1/recordings/"+rec.ID)
	}
	writeJSON(w, status, toRecordingJSON(rec))
}

func (s *server) listRecordings(w http.ResponseWriter, r *http.Request) {
	after, limit, ok := parsePage(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	f := scheduler.Filter{Channel: q.Get("channel")}
	if v := q.Get("mine"); v != "" {
		if v != "true" && v != "false" {
			problem(w, http.StatusBadRequest, codeInvalidRequest, "mine must be true or false")
			return
		}
		f.Mine = v == "true"
	}
	for _, v := range q["status"] {
		if !slices.Contains(scheduler.Statuses, scheduler.Status(v)) {
			problem(w, http.StatusBadRequest, codeInvalidRequest, "status is unknown")
			return
		}
		if !slices.Contains(f.Statuses, scheduler.Status(v)) {
			f.Statuses = append(f.Statuses, scheduler.Status(v))
		}
	}
	rs, err := s.Recordings.List(r.Context(), by(r), f, after, limit+1)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	rows := make([]recordingJSON, len(rs))
	for i, rec := range rs {
		rows[i] = toRecordingJSON(rec)
	}
	writePage(w, r, rows, limit, func(r recordingJSON) string { return r.ID })
}

func (s *server) getRecording(w http.ResponseWriter, r *http.Request) {
	rec, events, err := s.Recordings.Get(r.Context(), by(r), r.PathValue("id"))
	if err != nil {
		s.recordingError(w, r, err)
		return
	}
	out := recordingDetailJSON{toRecordingJSON(rec), toPartsJSON(rec.Parts), make([]eventJSON, len(events))}
	for i, e := range events {
		out.Events[i] = eventJSON(e)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) updateRecording(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Title         *string    `json:"title"`
		StartAt       *time.Time `json:"start_at"`
		EndAt         *time.Time `json:"end_at"`
		PaddingBefore *int64     `json:"padding_before_seconds"`
		PaddingAfter  *int64     `json:"padding_after_seconds"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	rec, err := s.Recordings.Update(r.Context(), by(r), r.PathValue("id"), scheduler.Change{Title: in.Title, Start: in.StartAt, End: in.EndAt,
		PaddingBefore: secondsIn(in.PaddingBefore), PaddingAfter: secondsIn(in.PaddingAfter)})
	if err != nil {
		s.recordingError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toRecordingJSON(rec))
}

func (s *server) cancelRecording(w http.ResponseWriter, r *http.Request) {
	rec, err := s.Recordings.Cancel(r.Context(), by(r), r.PathValue("id"))
	if err != nil {
		s.recordingError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toRecordingJSON(rec))
}

func (s *server) deleteRecording(w http.ResponseWriter, r *http.Request) {
	left, err := s.Recordings.Delete(r.Context(), by(r), r.PathValue("id"))
	switch {
	case err != nil:
		s.recordingError(w, r, err)
	case left != nil:
		writeJSON(w, http.StatusAccepted, toRecordingJSON(left))
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
