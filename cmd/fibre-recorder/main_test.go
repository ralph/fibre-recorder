package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ralph/fibre-recorder/internal/store"
)

func runCmd(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(context.Background(), args, nil, &out, &errb)
	return code, out.String(), errb.String()
}

func TestVersion(t *testing.T) {
	code, out, _ := runCmd(t, "version")
	if code != 0 || !strings.HasPrefix(out, "fibre-recorder dev") {
		t.Errorf("got %d %q", code, out)
	}
}

func TestUnknownCommand(t *testing.T) {
	if code, _, errOut := runCmd(t, "frobnicate"); code != 2 || !strings.Contains(errOut, "Usage") {
		t.Errorf("got %d %q", code, errOut)
	}
	if code, _, _ := runCmd(t); code != 2 {
		t.Errorf("no args: got %d", code)
	}
}

func TestBackupCommand(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "fibre-recorder.toml")
	args := []string{"backup", "--config", cfg, "--set", "paths.data=" + dir, "--set", "paths.recordings=" + filepath.Join(dir, "rec")}
	if code, _, _ := runCmd(t, args...); code == 0 {
		t.Fatal("backup without a database should fail")
	}
	if _, err := os.Stat(filepath.Join(dir, "fibre-recorder.db")); err == nil {
		t.Fatal("backup created a database")
	}
	st, err := store.Open(t.Context(), filepath.Join(dir, "fibre-recorder.db"), filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	code, out, errOut := runCmd(t, args...)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	path := strings.TrimSpace(out)
	if filepath.Dir(path) != filepath.Join(dir, "backups") {
		t.Errorf("snapshot at %q", path)
	}
	if _, err := os.Stat(path); err != nil {
		t.Error(err)
	}
}

func TestPairCommand(t *testing.T) {
	dir := t.TempDir()
	args := []string{"pair", "--config", filepath.Join(dir, "fibre-recorder.toml"), "--set", "paths.data=" + dir}
	if code, _, errOut := runCmd(t, args...); code == 0 || !strings.Contains(errOut, "start the server once") {
		t.Fatalf("pair without a database: %d %q", code, errOut)
	}
	st, err := store.Open(t.Context(), filepath.Join(dir, "fibre-recorder.db"), filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close() // the server keeps running while pair writes
	code, out, errOut := runCmd(t, args...)
	if code != 0 || !regexp.MustCompile(`^Pairing code: \d{6}\n`).MatchString(out) {
		t.Fatalf("exit %d, out %q, err %q", code, out, errOut)
	}
	var n int
	st.DB().QueryRow(`SELECT count(*) FROM pairing_codes`).Scan(&n)
	if n != 1 {
		t.Errorf("%d codes in the database, want 1", n)
	}
}

func TestHealthcheckCommand(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	args := []string{"healthcheck", "--config", filepath.Join(t.TempDir(), "none.toml"), "--set", "listen=" + srv.Listener.Addr().String()}
	if code, _, errOut := runCmd(t, args...); code != 0 {
		t.Errorf("exit %d: %s", code, errOut)
	}
	srv.Close()
	if code, _, errOut := runCmd(t, args...); code != 1 || errOut == "" {
		t.Errorf("without a server: exit %d, %q", code, errOut)
	}
}

func TestBusyCommand(t *testing.T) {
	dir := t.TempDir()
	args := []string{"busy", "--config", filepath.Join(dir, "fibre-recorder.toml"), "--set", "paths.data=" + dir}
	if code, _, _ := runCmd(t, args...); code == 0 {
		t.Fatal("busy without a database should fail")
	}
	st, err := store.Open(t.Context(), filepath.Join(dir, "fibre-recorder.db"), filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close() // the server keeps running
	if code, out, errOut := runCmd(t, args...); code != 0 || out != "idle\n" {
		t.Errorf("exit %d, out %q, err %q", code, out, errOut)
	}
}
