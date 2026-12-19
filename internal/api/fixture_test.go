package api

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/auth"
	"github.com/ralph/fibre-recorder/internal/clock"
	"github.com/ralph/fibre-recorder/internal/config"
	"github.com/ralph/fibre-recorder/internal/egress"
	"github.com/ralph/fibre-recorder/internal/library"
	"github.com/ralph/fibre-recorder/internal/playback"
	"github.com/ralph/fibre-recorder/internal/scheduler"
	"github.com/ralph/fibre-recorder/internal/store"
)

// lanClient is a private address: the default exposure "lan" lets it in.
const lanClient = "192.168.1.10:50000"

var t0 = time.Date(2026, 12, 13, 20, 0, 0, 0, time.UTC)

type fixture struct {
	h     http.Handler
	admin string // the admin token
	auth  *auth.Store
	clk   *clock.Fake
	cfg   config.Config
	logs  bytes.Buffer
	lib   *library.Library
	net   fakeNet
	db    *sql.DB
	done  chan struct{} // closed: the server stops
	srv   *server
}

// fakeNet serves bodies by URL to the library; a missing URL is a 404.
type fakeNet map[string]string

func (n fakeNet) Fetch(_ context.Context, req egress.Request) (*egress.Response, error) {
	body, ok := n[req.URL]
	if !ok {
		return nil, &egress.Error{URL: "http://iptv.example.invalid/•••", Err: &egress.StatusError{Code: 404}}
	}
	u, _ := url.Parse(req.URL)
	return &egress.Response{Body: io.NopCloser(strings.NewReader(body)), URL: u, Status: 200}, nil
}

// newFixture is a full handler on a real database. change adjusts the settings.
func newFixture(t *testing.T, change func(*config.Config)) *fixture {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, "fr.db"), filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	tokenFile := filepath.Join(dir, "admin-token")
	admin, _, err := auth.LoadAdminToken(tokenFile, true)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(tokenFile)
	f := &fixture{admin: strings.TrimSpace(string(raw)), clk: clock.NewFake(t0), cfg: config.Defaults("linux", "")}
	f.db = st.DB()
	f.cfg.Paths.Recordings = dir
	f.cfg.Name = "Test Recorder"
	if change != nil {
		change(&f.cfg)
	}
	f.auth = auth.New(st.DB(), f.clk)
	log := slog.New(slog.NewTextHandler(&f.logs, nil))
	f.net = fakeNet{}
	f.lib = library.New(st.DB(), f.clk, f.net, func() *config.Config { return &f.cfg }, log)
	sessions := playback.New(func() string { return dir }, f.clk)
	f.done = make(chan struct{})
	f.srv, f.h = newHandler(Deps{
		DB:       st,
		Auth:     f.auth,
		Requests: auth.NewRequests(f.clk),
		Library:  f.lib,
		// It isn't running: bookings stay what they are.
		Recordings: scheduler.New(scheduler.Options{DB: st.DB(), Clock: f.clk, Log: log, Config: func() *config.Config { return &f.cfg }, Library: f.lib, Viewers: sessions}),
		Playback:   sessions,
		Clock:      f.clk,
		Admin:      admin,
		Limiter:    auth.NewLimiter(f.clk),
		Config:     func() *config.Config { return &f.cfg },
		ServerID:   "test-server-id",
		Done:       f.done,
		Log:        log,
		LocalNetworks: func() []netip.Prefix {
			return []netip.Prefix{netip.MustParsePrefix("192.168.1.0/24"), netip.MustParsePrefix("2001:db8:1:2::/64")}
		},
	})
	return f
}

// do sends a request from lanClient unless a change sets another address.
func (f *fixture) do(method, path, token, body string, change ...func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = lanClient
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for _, c := range change {
		c(req)
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

func from(addr string) func(*http.Request) {
	return func(r *http.Request) { r.RemoteAddr = addr }
}

func header(k, v string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set(k, v) }
}

// refresh loads a playlist and its guide, or tries to.
func (f *fixture) refresh(t *testing.T, playlist string) {
	f.lib.RefreshPlaylist(t.Context(), playlist)
	f.lib.RefreshGuide(t.Context(), playlist)
}

// pair pairs a device of somebody, and returns it with its token.
func (f *fixture) pair(t *testing.T, person string) (auth.Device, string) {
	t.Helper()
	code, _, err := f.auth.NewPairingCode(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	d, token, err := f.auth.Pair(t.Context(), code, "Fibre Tuner", person)
	if err != nil {
		t.Fatal(err)
	}
	return d, token
}
