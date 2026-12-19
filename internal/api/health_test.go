package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ralph/fibre-recorder/internal/config"
)

type fakeDB struct{ err error }

func (f fakeDB) Ping(context.Context) error { return f.err }

func get(t *testing.T, h http.Handler, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = lanClient
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// healthHandler is a handler with only what the health routes use.
func healthHandler(db Pinger, recordings string) http.Handler {
	cfg := config.Defaults("linux", "")
	cfg.Paths.Recordings = recordings
	return NewHandler(Deps{DB: db, Config: func() *config.Config { return &cfg }})
}

func TestHealthz(t *testing.T) {
	code, body := get(t, healthHandler(fakeDB{}, t.TempDir()), "/healthz")
	if code != http.StatusOK || !strings.Contains(body, `"ok"`) {
		t.Errorf("got %d %s", code, body)
	}
}

func TestReadyz(t *testing.T) {
	code, body := get(t, healthHandler(fakeDB{}, t.TempDir()), "/readyz")
	if code != http.StatusOK {
		t.Errorf("healthy: got %d %s", code, body)
	}

	missing := filepath.Join(t.TempDir(), "secret-folder-name", "x")
	code, body = get(t, healthHandler(fakeDB{errors.New("disk I/O error at /config/fibre-recorder.db")}, missing), "/readyz")
	if code != http.StatusServiceUnavailable {
		t.Errorf("unhealthy: got %d", code)
	}
	for _, want := range []string{`"database":"unavailable"`, `"recordings":"not writable"`} {
		if !strings.Contains(body, want) {
			t.Errorf("body %s lacks %s", body, want)
		}
	}
	for _, leak := range []string{"secret-folder-name", "/config", "disk I/O"} {
		if strings.Contains(body, leak) {
			t.Errorf("body leaks %q: %s", leak, body)
		}
	}
}

func TestReadyzNeedsAFolder(t *testing.T) {
	file := filepath.Join(t.TempDir(), "recordings")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, body := get(t, healthHandler(fakeDB{}, file), "/readyz"); code != http.StatusServiceUnavailable {
		t.Errorf("recordings path is a file: got %d %s", code, body)
	}
	if os.Geteuid() == 0 {
		return // root enters any folder (CI runs the tests in a container)
	}
	noSearch := t.TempDir()
	if err := os.Chmod(noSearch, 0o200); err != nil { // writable, but can't be entered
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(noSearch, 0o700) })
	if code, body := get(t, healthHandler(fakeDB{}, noSearch), "/readyz"); code != http.StatusServiceUnavailable {
		t.Errorf("folder without search permission: got %d %s", code, body)
	}
}
