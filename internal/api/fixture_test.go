package api

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fibre-recorder/internal/auth"
	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/config"
	"fibre-recorder/internal/store"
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
	f.auth = auth.New(st.DB(), f.clk)
	f.h = NewHandler(Deps{
		DB:       st,
		Auth:     f.auth,
		Admin:    admin,
		Limiter:  auth.NewLimiter(f.clk),
		Config:   func() *config.Config { return &f.cfg },
		ServerID: "test-server-id",
		Log:      slog.New(slog.NewTextHandler(&f.logs, nil)),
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
