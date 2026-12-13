package api

import (
	"net/http"
	"os"

	"fibre-recorder/internal/buildinfo"
)

// info describes the server. Capabilities list only what works in this
// version (spec §7: nothing advertised before it works); later features
// switch them on.
func (s *server) info(w http.ResponseWriter, _ *http.Request) {
	cfg := s.Config()
	name := cfg.Name
	if name == "" {
		name, _ = os.Hostname()
	}
	if name == "" {
		name = "Fibre Recorder"
	}
	type capabilities struct {
		Sources             []string `json:"sources"`
		Protocols           []string `json:"protocols"`
		WatchWhileRecording bool     `json:"watch_while_recording"`
		RecordNow           bool     `json:"record_now"`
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
	}{
		ServerID:     s.ServerID,
		Name:         name,
		Version:      buildinfo.Version,
		PublicURL:    cfg.PublicURL,
		Exposure:     cfg.Exposure,
		Capabilities: capabilities{Sources: []string{}, Protocols: []string{}},
		Limits: limits{
			MaxConcurrent:      cfg.Recording.MaxConcurrent,
			MaxDurationSeconds: int64(cfg.Recording.MaxDuration.Seconds()),
		},
	})
}
