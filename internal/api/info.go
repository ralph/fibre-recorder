package api

import (
	"net/http"

	"github.com/ralph/fibre-recorder/internal/auth"
	"github.com/ralph/fibre-recorder/internal/buildinfo"
)

// info describes the server. Capabilities list only what works in this
// version (spec §7: nothing advertised before it works); later features
// switch them on.
func (s *server) info(w http.ResponseWriter, r *http.Request) {
	cfg := s.Config()
	type capabilities struct {
		Sources             []string `json:"sources"`
		Protocols           []string `json:"protocols"`
		WatchWhileRecording bool     `json:"watch_while_recording"`
		RecordNow           bool     `json:"record_now"`
		Events              bool     `json:"events"`    // GET /api/v1/events
		Positions           bool     `json:"positions"` // PUT /api/v1/recordings/{id}/position
		Series              bool     `json:"series"`    // /api/v1/series
	}
	type limits struct {
		MaxConcurrent      int   `json:"max_concurrent"`
		MaxDurationSeconds int64 `json:"max_duration_seconds"`
	}
	writeJSON(w, http.StatusOK, struct {
		ServerID     string       `json:"server_id"`
		Name         string       `json:"name"`
		Version      string       `json:"version"`
		PublicURL    string       `json:"public_url,omitempty"`
		Exposure     string       `json:"exposure"`
		Capabilities capabilities `json:"capabilities"`
		Limits       limits       `json:"limits"`
		Person       auth.Person  `json:"person"`
		Separate     bool         `json:"separate"`
	}{
		ServerID:     s.ServerID,
		Name:         cfg.DisplayName(),
		Version:      buildinfo.Version,
		PublicURL:    cfg.PublicURL,
		Exposure:     cfg.Exposure,
		Capabilities: capabilities{Sources: []string{"m3u"}, Protocols: []string{"ts", "hls"}, WatchWhileRecording: true, RecordNow: true, Events: true, Positions: true, Series: true},
		Limits: limits{
			MaxConcurrent:      cfg.Recording.MaxConcurrent,
			MaxDurationSeconds: int64(cfg.Recording.MaxDuration.Seconds()),
		},
		Person:   caller(r).Person,
		Separate: cfg.Recording.Separate,
	})
}
