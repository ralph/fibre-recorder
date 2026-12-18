package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// rc13Folder makes a data folder as rc.13 left it: a database with its
// migrations, and, if events, the event log, the socket and a backup pair.
func rc13Folder(t *testing.T, events bool) (path, backups string) {
	t.Helper()
	data := t.TempDir()
	path, backups = filepath.Join(data, "fibre-recorder.db"), filepath.Join(data, "backups")
	s, err := Open(t.Context(), path, backups)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range rc13Migrations {
		if _, err := s.DB().Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (?, 'x')`, v); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	if events {
		for _, f := range []string{"events/jetstream/stream", "fibre-recorder.sock", "backups/fibre-recorder-20261217T030000Z.events"} {
			p := filepath.Join(data, f)
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.WriteFile(filepath.Join(data, "admin-token"), []byte("fra_x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, backups
}

func TestSetAsideRC13(t *testing.T) {
	now := time.Date(2026, 12, 18, 9, 30, 0, 0, time.UTC)
	for _, events := range []bool{true, false} {
		path, backups := rc13Folder(t, events)
		data := filepath.Dir(path)
		moved, err := SetAsideRC13(t.Context(), path, backups, now)
		if err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(data, "rc13-20261218T093000Z"); moved != want {
			t.Fatalf("events %v: moved to %q, want %q", events, moved, want)
		}
		for _, f := range []string{"fibre-recorder.db", "events", "fibre-recorder.sock", "backups"} {
			if _, err := os.Stat(filepath.Join(data, f)); err == nil {
				t.Errorf("events %v: %s is still in the data folder", events, f)
			}
		}
		want := []string{"fibre-recorder.db"}
		if events {
			want = append(want, "events/jetstream/stream", "fibre-recorder.sock", "backups/fibre-recorder-20261217T030000Z.events")
		}
		for _, f := range want {
			if _, err := os.Stat(filepath.Join(moved, f)); err != nil {
				t.Errorf("events %v: %s wasn't set aside: %v", events, f, err)
			}
		}
		if _, err := os.Stat(filepath.Join(data, "admin-token")); err != nil {
			t.Errorf("events %v: the admin token went: %v", events, err)
		}

		// Then the server starts fresh.
		s, err := Open(t.Context(), path, backups)
		if err != nil {
			t.Fatalf("events %v: open after setting aside: %v", events, err)
		}
		s.Close()
	}
}

func TestSetAsideRC13LeavesOthers(t *testing.T) {
	data := t.TempDir()
	path, backups := filepath.Join(data, "fibre-recorder.db"), filepath.Join(data, "backups")

	// No database yet: a first start.
	if moved, err := SetAsideRC13(t.Context(), path, backups, time.Now()); err != nil || moved != "" {
		t.Fatalf("empty folder: moved %q, %v", moved, err)
	}

	// This line's own database.
	s, err := Open(t.Context(), path, backups)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if moved, err := SetAsideRC13(t.Context(), path, backups, time.Now()); err != nil || moved != "" {
		t.Fatalf("own database: moved %q, %v", moved, err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("own database went: %v", err)
	}
}

func TestRC13MigrationNumbersStayFree(t *testing.T) {
	_, err := open(t.Context(), filepath.Join(t.TempDir(), "x.db"), t.TempDir(),
		fstest.MapFS{"007_again.sql": {Data: []byte(`SELECT 1;`)}})
	if err == nil || !strings.Contains(err.Error(), "rc.13") {
		t.Fatalf("got %v", err)
	}
}
