package api

import (
	"log/slog"
	"net/http"
	"net/netip"
	"sync/atomic"

	"github.com/ralph/fibre-recorder/internal/auth"
	"github.com/ralph/fibre-recorder/internal/clock"
	"github.com/ralph/fibre-recorder/internal/config"
	"github.com/ralph/fibre-recorder/internal/library"
	"github.com/ralph/fibre-recorder/internal/playback"
	"github.com/ralph/fibre-recorder/internal/scheduler"
)

// Deps is what the handlers need.
type Deps struct {
	DB   Pinger
	Auth *auth.Store
	// Requests are the open pair requests (decision 51).
	Requests *auth.Requests
	Library  *library.Library
	// Recordings books and keeps the recordings.
	Recordings *scheduler.Scheduler
	Playback   *playback.Sessions
	Admin      auth.AdminToken
	Limiter    *auth.Limiter
	Config     func() *config.Config // the live settings (SIGHUP replaces them)
	ServerID   string
	Log        *slog.Logger
	Clock      clock.Clock
	// LocalNetworks are the networks the host is on; nil: its interfaces'.
	LocalNetworks func() []netip.Prefix
	// Done is closed when the server stops: event channels end then.
	Done <-chan struct{}
}

type server struct {
	Deps
	proxies  atomic.Pointer[proxySet] // trusted_proxies parsed for the current settings
	local    atomic.Pointer[localSet] // LocalNetworks, looked at now and then
	channels channels                 // the open event channels
}

// access is who may call a route. NewHandler applies it, so a route can't
// forget its checks; openapi_test.go matches it against each operation's
// security in api/openapi.yaml.
type access int

const (
	open    access = iota // no token (health checks; media, whose path has a secret)
	pairing               // no token, but failures count against the client
	token                 // the admin token or a device token
)

type route struct {
	method, path string
	access       access
	h            http.HandlerFunc
}

// routes is every endpoint.
func (s *server) routes() []route {
	return []route{
		{"GET", "/healthz", open, s.healthz},
		{"GET", "/readyz", open, s.readyz},
		{"POST", "/api/v1/pair", pairing, s.pair},
		{"POST", "/api/v1/proof", pairing, s.proof},
		{"POST", "/api/v1/pair-requests", pairing, s.askToPair},
		{"POST", "/api/v1/pair-requests/{id}/wait", pairing, s.waitToPair},
		{"GET", "/api/v1/pair-requests", token, s.listPairRequests},
		{"POST", "/api/v1/pair-requests/{id}/approve", token, s.approvePairRequest},
		{"DELETE", "/api/v1/pair-requests/{id}", token, s.denyPairRequest},
		{"GET", "/api/v1/info", token, s.info},
		{"GET", "/api/v1/events", token, s.events},
		{"POST", "/api/v1/pairing-codes", token, s.newPairingCode},
		{"GET", "/api/v1/devices", token, s.listDevices},
		{"DELETE", "/api/v1/devices/{id}", token, s.revokeDevice},
		{"POST", "/api/v1/playlists", token, s.addPlaylist},
		{"GET", "/api/v1/playlists", token, s.listPlaylists},
		{"GET", "/api/v1/playlists/{id}", token, s.getPlaylist},
		{"PATCH", "/api/v1/playlists/{id}", token, s.updatePlaylist},
		{"DELETE", "/api/v1/playlists/{id}", token, s.deletePlaylist},
		{"POST", "/api/v1/playlists/{id}/refresh", token, s.refreshPlaylist},
		{"GET", "/api/v1/channels", token, s.listChannels},
		{"GET", "/api/v1/channels/{id}", token, s.getChannel},
		{"GET", "/api/v1/guide", token, s.guide},
		{"POST", "/api/v1/recordings", token, s.addRecording},
		{"GET", "/api/v1/recordings", token, s.listRecordings},
		{"GET", "/api/v1/recordings/{id}", token, s.getRecording},
		{"PATCH", "/api/v1/recordings/{id}", token, s.updateRecording},
		{"DELETE", "/api/v1/recordings/{id}", token, s.deleteRecording},
		{"POST", "/api/v1/recordings/{id}/cancel", token, s.cancelRecording},
		{"GET", "/api/v1/recordings/{id}/thumbnail", token, s.thumbnail},
		{"POST", "/api/v1/recordings/{id}/playback", token, s.startPlayback},
		{"PUT", "/api/v1/recordings/{id}/position", token, s.setPosition},
		{"POST", "/api/v1/series", token, s.addSeries},
		{"GET", "/api/v1/series", token, s.listSeries},
		{"GET", "/api/v1/series/{id}", token, s.getSeries},
		{"PATCH", "/api/v1/series/{id}", token, s.updateSeries},
		{"DELETE", "/api/v1/series/{id}", token, s.deleteSeries},
		{"PUT", "/api/v1/series/{id}/showings", token, s.setShowing},
		{"GET", mediaPath + "{session}/{file}", open, s.media},
		{"GET", mediaPath + "{session}/{run}/{file}", open, s.media},
	}
}

// NewHandler returns the server's routes behind the exposure gate.
func NewHandler(d Deps) http.Handler {
	_, h := newHandler(d)
	return h
}

func newHandler(d Deps) (*server, http.Handler) {
	s := &server{Deps: d}
	mux := http.NewServeMux()
	for _, r := range s.routes() {
		var h http.Handler = r.h
		switch r.access {
		case pairing:
			h = s.limited(h)
		case token:
			h = s.limited(s.authed(h))
		}
		mux.Handle(r.method+" "+r.path, h)
	}
	mux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) {
		problem(w, http.StatusNotFound, codeNotFound, "no such API path")
	})
	return s, s.gate(mux)
}
