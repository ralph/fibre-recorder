package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/ralph/fibre-recorder/internal/auth"
	"github.com/ralph/fibre-recorder/internal/scheduler"
	"github.com/ralph/fibre-recorder/internal/series"
)

// Series rules (decision 58).

type seriesJSON struct {
	ID            string          `json:"id"`
	Title         string          `json:"title"`
	Family        bool            `json:"family"`
	ChannelID     string          `json:"channel_id"`
	ChannelName   string          `json:"channel_name"`
	Time          *seriesTimeJSON `json:"time,omitempty"`
	TimeZone      string          `json:"time_zone"`
	Repeats       bool            `json:"repeats"`
	PaddingBefore *int            `json:"padding_before_seconds,omitempty"`
	PaddingAfter  *int            `json:"padding_after_seconds,omitempty"`
	People        []auth.Person   `json:"people"`
	Mine          bool            `json:"mine"`
	Scheduled     int             `json:"scheduled"`
	NextStart     time.Time       `json:"next_start,omitzero"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
}

// seriesDetailJSON is one series on its own.
type seriesDetailJSON struct {
	seriesJSON
	Showings   []showingJSON `json:"showings"`
	GuideUntil time.Time     `json:"guide_until,omitzero"`
}

type showingJSON struct {
	Start       time.Time     `json:"start"`
	End         time.Time     `json:"end"`
	Title       string        `json:"title"`
	Subtitle    string        `json:"subtitle,omitempty"`
	Reason      series.Reason `json:"reason"`
	RepeatOf    time.Time     `json:"repeat_of,omitzero"`
	RecordingID string        `json:"recording_id,omitempty"`
}

// seriesTimeJSON is when a show has to start. Without days it's every day.
type seriesTimeJSON struct {
	At   string   `json:"at"` // "18:30"
	Days []string `json:"days,omitempty"`
}

// weekdays are the names of the days, by time.Weekday.
var weekdays = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

// read returns the time, nothing for nil, or answers with what's wrong.
func (t *seriesTimeJSON) read(w http.ResponseWriter) (at *series.Clock, days []time.Weekday, ok bool) {
	if t == nil {
		return nil, nil, true
	}
	c, err := time.Parse("15:04", t.At)
	if err != nil || len(t.At) != len("15:04") {
		problem(w, http.StatusBadRequest, codeInvalidRequest, `time.at must be a time of day like "08:30"`)
		return nil, nil, false
	}
	for _, name := range t.Days {
		d := slices.Index(weekdays, name)
		if d < 0 {
			problem(w, http.StatusBadRequest, codeInvalidRequest, "time.days must be of sun, mon, tue, wed, thu, fri, sat")
			return nil, nil, false
		}
		days = append(days, time.Weekday(d))
	}
	return new(series.Clock(c.Hour()*60 + c.Minute())), days, true
}

// nullable tells null, for the default, from a field that isn't there, for no
// change.
type nullable[T any] struct {
	given bool
	to    *T
}

func (n *nullable[T]) UnmarshalJSON(b []byte) error {
	n.given = true
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields() // what the outer decoder was told doesn't get here
	return dec.Decode(&n.to)
}

// secondsOr is secondsIn for a number that can be null.
func secondsOr(n nullable[int64]) **time.Duration {
	if !n.given {
		return nil
	}
	return new(secondsIn(n.to))
}

func toSeriesJSON(r *scheduler.Series) seriesJSON {
	seconds := func(d *time.Duration) *int {
		if d == nil {
			return nil
		}
		n := int(*d / time.Second)
		return &n
	}
	out := seriesJSON{ID: r.ID, Title: r.Title, Family: r.Rule.Family, ChannelID: r.ChannelID, ChannelName: r.ChannelName, TimeZone: r.Rule.Zone.String(),
		Repeats: r.Rule.Repeats, PaddingBefore: seconds(r.PaddingBefore), PaddingAfter: seconds(r.PaddingAfter), People: r.People, Mine: r.Mine,
		Scheduled: r.Scheduled, NextStart: r.NextStart, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
	if at := r.Rule.At; at != nil {
		out.Time = &seriesTimeJSON{At: fmt.Sprintf("%02d:%02d", *at/60, *at%60)}
		for _, d := range r.Rule.Days {
			out.Time.Days = append(out.Time.Days, weekdays[d])
		}
	}
	return out
}

func (s *server) addSeries(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ChannelID string `json:"channel_id"`
		Programme struct {
			Start time.Time `json:"start"`
			Title string    `json:"title"`
		} `json:"programme"`
		Family        bool            `json:"family"`
		Time          *seriesTimeJSON `json:"time"`
		TimeZone      string          `json:"time_zone"`
		Repeats       bool            `json:"repeats"`
		PaddingBefore *int64          `json:"padding_before_seconds"`
		PaddingAfter  *int64          `json:"padding_after_seconds"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	at, days, ok := in.Time.read(w)
	if !ok {
		return
	}
	req := scheduler.SeriesRequest{ChannelID: in.ChannelID, Programme: scheduler.ProgrammeRef(in.Programme), Family: in.Family, At: at, Days: days, Zone: in.TimeZone,
		Repeats: in.Repeats, PaddingBefore: secondsIn(in.PaddingBefore), PaddingAfter: secondsIn(in.PaddingAfter)}
	made, created, err := s.Recordings.CreateSeries(r.Context(), by(r), req)
	if err != nil {
		s.recordingError(w, r, err)
		return
	}
	status := http.StatusOK // it was there already
	if created {
		status = http.StatusCreated
		w.Header().Set("Location", "/api/v1/series/"+made.ID)
	}
	writeJSON(w, status, toSeriesJSON(made))
}

func (s *server) listSeries(w http.ResponseWriter, r *http.Request) {
	after, limit, ok := parsePage(w, r)
	if !ok {
		return
	}
	all, err := s.Recordings.ListSeries(r.Context(), by(r), after, limit+1)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	rows := make([]seriesJSON, len(all))
	for i, one := range all {
		rows[i] = toSeriesJSON(one)
	}
	writePage(w, r, rows, limit, func(r seriesJSON) string { return r.ID })
}

func (s *server) getSeries(w http.ResponseWriter, r *http.Request) {
	one, coming, until, err := s.Recordings.GetSeries(r.Context(), by(r), r.PathValue("id"))
	if err != nil {
		s.recordingError(w, r, err)
		return
	}
	out := seriesDetailJSON{toSeriesJSON(one), make([]showingJSON, len(coming)), until}
	for i, c := range coming {
		out.Showings[i] = showingJSON{Start: c.Start, End: c.End, Title: c.Title, Subtitle: c.Subtitle, Reason: c.Reason, RepeatOf: c.Of, RecordingID: c.RecordingID}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) updateSeries(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Title         *string                  `json:"title"`
		Time          nullable[seriesTimeJSON] `json:"time"`
		Repeats       *bool                    `json:"repeats"`
		PaddingBefore nullable[int64]          `json:"padding_before_seconds"`
		PaddingAfter  nullable[int64]          `json:"padding_after_seconds"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	at, days, ok := in.Time.to.read(w)
	if !ok {
		return
	}
	c := scheduler.SeriesChange{Title: in.Title, At: at, AnyTime: in.Time.given && at == nil, Repeats: in.Repeats, PaddingBefore: secondsOr(in.PaddingBefore), PaddingAfter: secondsOr(in.PaddingAfter)}
	if at != nil {
		c.Days = &days
	}
	changed, err := s.Recordings.UpdateSeries(r.Context(), by(r), r.PathValue("id"), c)
	if err != nil {
		s.recordingError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toSeriesJSON(changed))
}

func (s *server) deleteSeries(w http.ResponseWriter, r *http.Request) {
	if err := s.Recordings.DeleteSeries(r.Context(), by(r), r.PathValue("id")); err != nil {
		s.recordingError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// setShowing has one showing recorded after all, or not.
func (s *server) setShowing(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Start  time.Time `json:"start"`
		Title  string    `json:"title"`
		Record *bool     `json:"record"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Record == nil {
		problem(w, http.StatusBadRequest, codeInvalidRequest, "record must be true or false")
		return
	}
	if err := s.Recordings.SetShowing(r.Context(), by(r), r.PathValue("id"), scheduler.ProgrammeRef{Start: in.Start, Title: in.Title}, *in.Record); err != nil {
		s.recordingError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
