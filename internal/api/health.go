// Package api holds the HTTP handlers.
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"syscall"
	"time"
)

// access(2)'s W_OK and X_OK: creating a file needs both on the folder.
const (
	wOK = 0x2
	xOK = 0x1
)

// Pinger is anything that can say it's reachable (the store).
type Pinger interface {
	Ping(ctx context.Context) error
}

// Health is what /readyz checks.
type Health struct {
	DB        Pinger
	MediaRoot string
}

// NewHandler returns the server's routes. Later features add theirs here.
func NewHandler(h Health) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", h.ready)
	return mux
}

// ready reports whether the database answers and the recordings folder is
// writable. It names failing checks but never paths or error details.
func (h Health) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	checks := map[string]string{"database": "ok", "recordings": "ok"}
	status := http.StatusOK
	if err := h.DB.Ping(ctx); err != nil {
		checks["database"], status = "unavailable", http.StatusServiceUnavailable
	}
	// access(2) asks the kernel without writing, so frequent health probes
	// don't keep a NAS's disks awake. (Windows support is M3.)
	if fi, err := os.Stat(h.MediaRoot); err != nil || !fi.IsDir() || syscall.Access(h.MediaRoot, wOK|xOK) != nil {
		checks["recordings"], status = "not writable", http.StatusServiceUnavailable
	}
	body := map[string]any{"status": "ok", "checks": checks}
	if status != http.StatusOK {
		body["status"] = "unavailable"
	}
	writeJSON(w, status, body)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
