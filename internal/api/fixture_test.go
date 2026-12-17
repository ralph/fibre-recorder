package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"fibre-recorder/internal/auth"
	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/config"
	"fibre-recorder/internal/egress"
	"fibre-recorder/internal/events"
	"fibre-recorder/internal/library"
	"fibre-recorder/internal/playback"
	"fibre-recorder/internal/recorder"
	"fibre-recorder/internal/scheduler"
	"fibre-recorder/internal/store"

	"github.com/google/uuid"
)

// lanClient is a private address: the default exposure "lan" lets it in.
const lanClient = "192.168.1.10:50000"

var t0 = time.Date(2026, 12, 13, 20, 0, 0, 0, time.UTC)

type fixture struct {
	h      http.Handler
	admin  string // the admin token
	auth   *auth.Store
	clk    *clock.Fake
	cfg    config.Config
	logs   bytes.Buffer
	lib    *library.Library
	net    fakeNet
	events *events.Log
	stream *events.Writer
	rec    *scheduler.Scheduler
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
	f.cfg.Paths.Recordings = dir
	f.cfg.Name = "Test Recorder"
	if change != nil {
		change(&f.cfg)
	}
	log := slog.New(slog.NewTextHandler(&f.logs, nil))
	f.net = fakeNet{}
	f.lib = library.New(st.DB(), f.clk, f.net, func() *config.Config { return &f.cfg }, log)
	sessions := playback.New(func() string { return dir }, f.clk)
	ev, err := events.Open(t.Context(), events.Options{Dir: filepath.Join(dir, "events")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ev.Close)
	f.events = ev
	f.stream = events.NewWriter(ev)
	f.auth = auth.New(f.stream, f.clk)
	// It isn't running: bookings stay what they are.
	f.rec = scheduler.New(scheduler.Options{DB: st.DB(), Stream: f.stream, People: f.auth, Clock: f.clk, Log: log, Config: func() *config.Config { return &f.cfg }, Library: f.lib, Viewers: sessions})
	if err := f.stream.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.lib.Recordings = f.rec
	f.h = NewHandler(Deps{
		DB:         st,
		Events:     fakeDB{},
		Auth:       f.auth,
		Library:    f.lib,
		Recordings: f.rec,
		Playback:   sessions,
		Clock:      f.clk,
		Admin:      admin,
		Limiter:    auth.NewLimiter(f.clk),
		Config:     func() *config.Config { return &f.cfg },
		ServerID:   "test-server-id",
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

// happen writes a recording's events on the stream, kind and data, as if the
// scheduler had: it doesn't run here.
func (f *fixture) happen(t *testing.T, id string, kindsAndData ...string) {
	t.Helper()
	c := events.Commit{ID: uuid.Must(uuid.NewV7()).String(), By: "recorder", At: f.clk.Now()}
	for i := 0; i < len(kindsAndData); i += 2 {
		c.Events = append(c.Events, events.Event{Topic: "recording", ID: id, Kind: kindsAndData[i], Data: json.RawMessage(kindsAndData[i+1])})
	}
	last, err := f.events.Last(t.Context())
	if err == nil {
		_, err = f.events.Append(t.Context(), last, c)
	}
	if err == nil {
		err = f.stream.Sync(t.Context())
	}
	if err != nil {
		t.Fatal(err)
	}
}

// lifeTo is what a recording that has media goes through to a state.
func lifeTo(state scheduler.State, outcome recorder.Outcome, dir string) []string {
	media := []string{"media", `{"tracks":[{}]}`}
	began := slices.Concat(media, []string{"began", `{"dir":` + strconv.Quote(dir) + `}`})
	if outcome == recorder.Failed {
		return slices.Concat(began, []string{"failed", `{"reasons":["source_unavailable"]}`})
	}
	joining := slices.Concat(began, []string{"ended", `{}`, "captured", `{"outcome":"` + string(outcome) + `","tracks":[{}]}`})
	tidying := slices.Concat(joining, []string{"finished", `{}`, "made", `{"parts":[{}]}`})
	done := slices.Concat(tidying, []string{"tidied", `{}`})
	return map[scheduler.State][]string{
		scheduler.StateWaiting:   slices.Concat(media, []string{"blocked", `{}`}),
		scheduler.StateRecording: began,
		scheduler.StateEnding:    slices.Concat(began, []string{"stopped", `{}`}),
		scheduler.StateJoining:   joining,
		scheduler.StatePending:   slices.Concat(joining, []string{"finished", `{}`, "deferred", `{"reason":"no_space"}`}),
		scheduler.StateTidying:   tidying,
		scheduler.StateDone:      done,
		scheduler.StateDeleting:  slices.Concat(done, []string{"deleting", `{}`}),
	}[state]
}
