package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"fibre-recorder/internal/library"
	"fibre-recorder/internal/logging"
)

// Guide requests are bounded (spec §7).
const (
	maxGuideRange    = 48 * time.Hour
	defaultGuideSpan = 6 * time.Hour
	maxGuideChannels = 100
)

// What the state of a refresh can be.
const (
	refreshPending = "pending" // it's due, or it's going on
	refreshOK      = "ok"
	refreshFailed  = "failed"
	refreshNone    = "none" // there's no guide
)

type refreshJSON struct {
	State       string    `json:"state"`
	RefreshedAt time.Time `json:"refreshed_at,omitzero"`
	NextAt      time.Time `json:"next_at"`
	Error       string    `json:"error,omitempty"`
	Failures    int       `json:"failures"`
}

type playlistJSON struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	ClientRef       string    `json:"client_ref,omitempty"`
	URL             string    `json:"url"`
	GuideURL        string    `json:"guide_url,omitempty"`
	GuideURLSource  string    `json:"guide_url_source,omitempty"`
	ConnectionLimit int       `json:"connection_limit,omitempty"`
	Channels        int       `json:"channels"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
	Refresh         struct {
		Playlist refreshJSON `json:"playlist"`
		Guide    refreshJSON `json:"guide"`
	} `json:"refresh"`
}

// toPlaylistJSON redacts the URLs: they often carry the subscription's
// credentials (decision 2).
func (s *server) toPlaylistJSON(p library.Playlist) playlistJSON {
	j := playlistJSON{
		ID: p.ID, Name: p.Name, ClientRef: p.ClientRef, URL: logging.RedactURL(p.URL),
		ConnectionLimit: p.ConnectionLimit, Channels: p.Channels, CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
	}
	if g := p.EffectiveGuideURL(); g != "" {
		j.GuideURL, j.GuideURLSource = logging.RedactURL(g), "playlist"
		if p.GuideURL != "" {
			j.GuideURLSource = "client"
		}
	}
	now := s.Clock.Now()
	j.Refresh.Playlist = toRefreshJSON(p.Playlist, now)
	j.Refresh.Guide = toRefreshJSON(p.Guide, now)
	if j.GuideURL == "" && j.Refresh.Guide.State == refreshOK {
		j.Refresh.Guide.State = refreshNone
	}
	return j
}

func toRefreshJSON(r library.RefreshState, now time.Time) refreshJSON {
	j := refreshJSON{State: refreshOK, RefreshedAt: r.RefreshedAt, NextAt: r.NextAt, Error: r.Error, Failures: r.Failures}
	switch {
	case !r.NextAt.After(now):
		j.State = refreshPending
	case r.Error != "":
		j.State = refreshFailed
	}
	return j
}

// playlistInput is library.Input with JSON names (same fields, same order).
type playlistInput struct {
	Name            *string `json:"name"`
	ClientRef       *string `json:"client_ref"`
	URL             *string `json:"url"`
	GuideURL        *string `json:"guide_url"`
	ConnectionLimit *int    `json:"connection_limit"`
}

// libraryError answers for the library's errors.
func (s *server) libraryError(w http.ResponseWriter, r *http.Request, err error, what string) {
	switch {
	case errors.Is(err, library.ErrNotFound):
		problem(w, http.StatusNotFound, codeNotFound, "no such "+what)
	case errors.Is(err, library.ErrInvalidInput):
		problem(w, http.StatusBadRequest, codeInvalidRequest, err.Error()) // names the field, never quotes a URL
	case errors.Is(err, library.ErrTooMany):
		problem(w, http.StatusConflict, codeLimitReached, err.Error())
	default:
		s.internalError(w, r, err)
	}
}

func (s *server) addPlaylist(w http.ResponseWriter, r *http.Request) {
	var in playlistInput
	if !decodeJSON(w, r, &in) {
		return
	}
	p, created, err := s.Library.Add(r.Context(), library.Input(in))
	if err != nil {
		s.libraryError(w, r, err, "playlist")
		return
	}
	status := http.StatusOK // an existing client_ref: updated
	if created {
		status = http.StatusCreated
		w.Header().Set("Location", "/api/v1/playlists/"+p.ID)
		s.Log.Info("playlist added", "playlist", p.ID)
	}
	writeJSON(w, status, s.toPlaylistJSON(p))
}

func (s *server) listPlaylists(w http.ResponseWriter, r *http.Request) {
	after, limit, ok := parsePage(w, r)
	if !ok {
		return
	}
	ps, err := s.Library.List(r.Context(), after, limit+1)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	rows := make([]playlistJSON, len(ps))
	for i, p := range ps {
		rows[i] = s.toPlaylistJSON(p)
	}
	writePage(w, r, rows, limit, func(p playlistJSON) string { return p.ID })
}

func (s *server) getPlaylist(w http.ResponseWriter, r *http.Request) {
	p, err := s.Library.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		s.libraryError(w, r, err, "playlist")
		return
	}
	writeJSON(w, http.StatusOK, s.toPlaylistJSON(p))
}

func (s *server) updatePlaylist(w http.ResponseWriter, r *http.Request) {
	var in playlistInput
	if !decodeJSON(w, r, &in) {
		return
	}
	p, err := s.Library.Update(r.Context(), r.PathValue("id"), library.Input(in))
	if err != nil {
		s.libraryError(w, r, err, "playlist")
		return
	}
	writeJSON(w, http.StatusOK, s.toPlaylistJSON(p))
}

func (s *server) deletePlaylist(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := s.Library.Delete(r.Context(), id)
	var used *library.InUseError
	if errors.As(err, &used) {
		problemWith(w, http.StatusConflict, codePlaylistInUse, "cancel the recordings on this playlist's channels first", map[string]any{"recordings": used.Recordings})
		return
	}
	if err != nil {
		s.libraryError(w, r, err, "playlist")
		return
	}
	s.Log.Info("playlist deleted", "playlist", id)
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) refreshPlaylist(w http.ResponseWriter, r *http.Request) {
	if err := s.Library.RequestRefresh(r.Context(), r.PathValue("id")); err != nil {
		s.libraryError(w, r, err, "playlist")
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

type channelJSON struct {
	ID         string    `json:"id"`
	PlaylistID string    `json:"playlist_id"`
	Position   int       `json:"position"`
	Name       string    `json:"name"`
	Number     string    `json:"number,omitempty"`
	Group      string    `json:"group,omitempty"`
	Logo       string    `json:"logo,omitempty"`
	TvgID      string    `json:"tvg_id,omitempty"`
	GoneAt     time.Time `json:"gone_at,omitzero"`
}

func (s *server) listChannels(w http.ResponseWriter, r *http.Request) {
	after, limit, ok := parsePage(w, r)
	if !ok {
		return
	}
	cs, err := s.Library.Channels(r.Context(), r.URL.Query().Get("playlist"), after, limit+1)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	rows := make([]channelJSON, len(cs))
	for i, c := range cs {
		rows[i] = toChannelJSON(c)
	}
	writePage(w, r, rows, limit, func(c channelJSON) string { return c.ID })
}

func (s *server) getChannel(w http.ResponseWriter, r *http.Request) {
	c, err := s.Library.Channel(r.Context(), r.PathValue("id"))
	if err != nil {
		s.libraryError(w, r, err, "channel")
		return
	}
	writeJSON(w, http.StatusOK, toChannelJSON(c))
}

// toChannelJSON names each field, so a field the library adds (capture
// will want more) never reaches the API by accident.
func toChannelJSON(c library.Channel) channelJSON {
	return channelJSON{ID: c.ID, PlaylistID: c.PlaylistID, Position: c.Position, Name: c.Name, Number: c.Number,
		Group: c.Group, Logo: c.Logo, TvgID: c.TvgID, GoneAt: c.GoneAt}
}

type programmeJSON struct {
	ChannelID   string    `json:"channel_id"`
	Start       time.Time `json:"start"`
	End         time.Time `json:"end"`
	Title       string    `json:"title"`
	Subtitle    string    `json:"subtitle,omitempty"`
	Description string    `json:"description,omitempty"`
	Episode     string    `json:"episode,omitempty"`
	Category    string    `json:"category,omitempty"`
	Image       string    `json:"image,omitempty"`
}

func (s *server) guide(w http.ResponseWriter, r *http.Request) {
	after, limit, ok := parsePage(w, r)
	if !ok {
		return
	}
	// A guide cursor carries its page's window, so pages of a request
	// without from and to don't drift with the clock.
	var window []string
	if after != "" {
		window = strings.SplitN(after, "\x00", 3)
		if len(window) == 3 {
			after = window[2]
		}
	}
	cursor, ok := library.ParseGuideCursor(after)
	if !ok || len(window) == 1 || len(window) == 2 {
		problem(w, http.StatusBadRequest, codeInvalidRequest, "cursor is invalid")
		return
	}
	q := r.URL.Query()
	if len(window) == 3 {
		q.Set("from", window[0])
		q.Set("to", window[1])
	}
	channels := q["channel"]
	if len(channels) > maxGuideChannels {
		problem(w, http.StatusBadRequest, codeInvalidRequest, fmt.Sprintf("at most %d channels per request", maxGuideChannels))
		return
	}
	from, ok := timeParam(w, q, "from", s.Clock.Now())
	if !ok {
		return
	}
	to, ok := timeParam(w, q, "to", from.Add(defaultGuideSpan))
	if !ok {
		return
	}
	if !to.After(from) || to.Sub(from) > maxGuideRange {
		problem(w, http.StatusBadRequest, codeInvalidRequest, fmt.Sprintf("to must be after from, at most %d hours", int(maxGuideRange.Hours())))
		return
	}
	ps, err := s.Library.Guide(r.Context(), channels, from, to, cursor, limit+1)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	rows := make([]programmeJSON, len(ps))
	for i, p := range ps {
		rows[i] = programmeJSON{ChannelID: p.ChannelID, Start: p.Start, End: p.End, Title: p.Title, Subtitle: p.Subtitle,
			Description: p.Description, Episode: p.Episode, Category: p.Category, Image: p.Image}
	}
	writePage(w, r, rows, limit, func(p programmeJSON) string {
		return from.Format(time.RFC3339Nano) + "\x00" + to.Format(time.RFC3339Nano) + "\x00" + library.CursorAfter(p.ChannelID, p.Start, p.Title).Key()
	})
}

// timeParam reads an optional RFC 3339 query parameter, answering 400
// itself when it is malformed.
func timeParam(w http.ResponseWriter, q url.Values, name string, def time.Time) (time.Time, bool) {
	v := q.Get(name)
	if v == "" {
		return def, true
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		problem(w, http.StatusBadRequest, codeInvalidRequest, name+" must be an RFC 3339 time")
		return time.Time{}, false
	}
	return t, true
}
