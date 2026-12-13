package api

import (
	"log/slog"
	"net/http"

	"fibre-recorder/internal/auth"
	"fibre-recorder/internal/config"
)

// Deps is what the handlers need.
type Deps struct {
	DB       Pinger
	Auth     *auth.Store
	Admin    auth.AdminToken
	Limiter  *auth.Limiter
	Config   func() *config.Config // the live settings (SIGHUP replaces them)
	ServerID string
	Log      *slog.Logger
}

type server struct{ Deps }

type route struct {
	method, path string
	h            http.Handler
}

// routes is every endpoint. openapi_test.go checks it against api/openapi.yaml.
func (s *server) routes() []route {
	return []route{
		{"GET", "/healthz", http.HandlerFunc(s.healthz)},
		{"GET", "/readyz", http.HandlerFunc(s.readyz)},
		{"POST", "/api/v1/pair", http.HandlerFunc(s.pair)},
		{"GET", "/api/v1/info", s.authed(s.info)},
		{"POST", "/api/v1/pairing-codes", s.authed(s.newPairingCode)},
		{"GET", "/api/v1/devices", s.authed(s.listDevices)},
		{"DELETE", "/api/v1/devices/{id}", s.authed(s.revokeDevice)},
	}
}

// NewHandler returns the server's routes behind the exposure gate.
func NewHandler(d Deps) http.Handler {
	s := &server{d}
	mux := http.NewServeMux()
	for _, r := range s.routes() {
		mux.Handle(r.method+" "+r.path, r.h)
	}
	mux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) {
		problem(w, http.StatusNotFound, "not_found", "no such API path")
	})
	return s.gate(mux)
}
