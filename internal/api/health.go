// Package api holds the HTTP handlers.
package api

import (
	"context"
	"net/http"
	"os"
	"syscall"
	"time"
)

// Pinger is anything that can say it's reachable (the store).
type Pinger interface {
	Ping(ctx context.Context) error
}

// Readier says whether it takes work (the event log).
type Readier interface {
	Ready(ctx context.Context) error
}

// access(2)'s W_OK and X_OK: creating a file needs both on the folder.
const (
	wOK = 0x2
	xOK = 0x1
)

func (s *server) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// readyz reports whether the database and the event log answer and the
// recordings folder is writable. It names failing checks but never paths or error details.
func (s *server) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	checks := map[string]string{"database": "ok", "recordings": "ok"}
	status := http.StatusOK
	if err := s.DB.Ping(ctx); err != nil {
		checks["database"], status = "unavailable", http.StatusServiceUnavailable
	}
	if s.Events != nil {
		checks["events"] = "ok"
		if err := s.Events.Ready(ctx); err != nil {
			checks["events"], status = "unavailable", http.StatusServiceUnavailable
		}
	}
	// access(2) asks the kernel without writing, so frequent health probes
	// don't keep a NAS's disks awake. (Windows support is M3.)
	root := s.Config().Paths.Recordings
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() || syscall.Access(root, wOK|xOK) != nil {
		checks["recordings"], status = "not writable", http.StatusServiceUnavailable
	}
	body := map[string]any{"status": "ok", "checks": checks}
	if status != http.StatusOK {
		body["status"] = "unavailable"
	}
	writeJSON(w, status, body)
}
