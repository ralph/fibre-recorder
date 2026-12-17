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
	"time"

	"fibre-recorder/internal/backup"
	"fibre-recorder/internal/events"
	"fibre-recorder/internal/fsutil"
	"fibre-recorder/internal/store"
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
	for _, f := range []string{path, backup.EventsPath(path)} {
		if _, err := os.Stat(f); err != nil {
			t.Error(err)
		}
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
	// Without a server, nothing records.
	if code, out, errOut := runCmd(t, args...); code != 0 || out != "idle\n" {
		t.Errorf("exit %d, out %q, err %q", code, out, errOut)
	}
	// A server that doesn't answer may record.
	unlock, err := fsutil.Lock(filepath.Join(dir, "server.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if code, _, errOut := runCmd(t, args...); code != 1 || !strings.Contains(errOut, "doesn't answer") {
		t.Errorf("exit %d, %q", code, errOut)
	}
}

func TestRestoreCommand(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	flags := []string{"--config", filepath.Join(dir, "fibre-recorder.toml"), "--set", "paths.data=" + dir, "--set", "paths.recordings=" + filepath.Join(dir, "rec")}
	db := filepath.Join(dir, "fibre-recorder.db")
	st, err := store.Open(ctx, db, filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	appendEvent(t, dir, 0, "before")

	code, out, errOut := runCmd(t, append([]string{"backup"}, flags...)...)
	if code != 0 {
		t.Fatalf("backup: exit %d: %s", code, errOut)
	}
	snapshot := filepath.Base(strings.TrimSpace(out))

	// What happens after the snapshot is what the restore undoes.
	appendEvent(t, dir, 1, "after")
	st, err = store.OpenCurrent(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().ExecContext(ctx, `UPDATE meta SET value = 'changed' WHERE key = 'server_id'`); err != nil {
		t.Fatal(err)
	}
	st.Close()

	if code, _, _ := runCmd(t, append([]string{"restore"}, flags...)...); code != 2 {
		t.Errorf("restore without a snapshot: exit %d", code)
	}
	if code, _, _ := runCmd(t, append(append([]string{"restore"}, flags...), "fibre-recorder-19700101T000000Z.db")...); code != 1 {
		t.Errorf("restore of a snapshot that isn't there: exit %d", code)
	}
	if code, _, errOut := runCmd(t, append(append([]string{"restore"}, flags...), db)...); code != 1 || !strings.Contains(errOut, "the database itself") {
		t.Errorf("restore of the live database: exit %d: %s", code, errOut)
	}
	// What an interrupted restore left is looked at first.
	if err := os.Mkdir(filepath.Join(dir, "events.old"), 0o700); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := runCmd(t, append(append([]string{"restore"}, flags...), snapshot)...); code != 1 || !strings.Contains(errOut, "interrupted") {
		t.Errorf("restore after an interrupted one: exit %d: %s", code, errOut)
	}
	os.Remove(filepath.Join(dir, "events.old"))
	code, out, errOut = runCmd(t, append(append([]string{"restore"}, flags...), snapshot)...)
	if code != 0 {
		t.Fatalf("restore: exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, "restored "+snapshot) {
		t.Errorf("restore said %q", out)
	}
	st, err = store.OpenExisting(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if id, _ := st.ServerID(ctx); id == "changed" {
		t.Error("the database wasn't restored")
	}
	// The event log has the snapshot's one commit, not the one after it.
	appendEvent(t, dir, 1, "next")

	// A copy without an event log, like the one before an update, leaves it.
	b, err := os.ReadFile(filepath.Join(dir, "backups", snapshot))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "backups", "pre-migration-002-20261217T030000Z.db"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = runCmd(t, append(append([]string{"restore"}, flags...), "pre-migration-002-20261217T030000Z.db")...)
	if code != 0 || !strings.Contains(out, "stays as it is") {
		t.Fatalf("restore without an event log: exit %d: %s%s", code, out, errOut)
	}
	appendEvent(t, dir, 2, "after-that")
}

func appendEvent(t *testing.T, dir string, last uint64, id string) {
	t.Helper()
	l, err := events.Open(t.Context(), events.Options{Dir: filepath.Join(dir, "events")})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c := events.Commit{ID: id, By: "recorder", At: time.Now(), Events: []events.Event{{Topic: "recording", ID: "r1", Kind: "booked", Data: []byte(`{}`)}}}
	if _, err := l.Append(t.Context(), last, c); err != nil {
		t.Fatal(err)
	}
}
