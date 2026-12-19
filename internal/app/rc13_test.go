package app

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/config"
	"github.com/ralph/fibre-recorder/internal/store"
)

var rc13Now = time.Date(2026, 12, 18, 9, 30, 0, 0, time.UTC)

// rc13Folder is a data folder with rc.13's event log, socket and a backup
// pair, and a database of this line's, made retired if retired.
func rc13Folder(t *testing.T, retired bool) config.Config {
	t.Helper()
	cfg := config.Defaults("linux", "")
	cfg.Paths.Data = t.TempDir()
	st, err := store.Open(t.Context(), cfg.DatabasePath(), cfg.BackupDir())
	if err != nil {
		t.Fatal(err)
	}
	if retired {
		if _, err := st.DB().Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (7, 'x')`); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	for _, f := range []string{"admin-token", "events/jetstream/stream", "fibre-recorder.sock", "backups/fibre-recorder-20261217T030000Z.events"} {
		touch(t, cfg.Paths.Data, f)
	}
	return cfg
}

// touch writes a file under dir, with its folders.
func touch(t *testing.T, dir, name string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// where checks which of names are in dir.
func where(t *testing.T, dir string, in bool, names ...string) {
	t.Helper()
	for _, n := range names {
		if _, err := os.Stat(filepath.Join(dir, n)); (err == nil) != in {
			t.Errorf("%s in %s: %v, want %v", n, filepath.Base(dir), err == nil, in)
		}
	}
}

func TestOpenStoreSetsAsideRC13(t *testing.T) {
	cfg := rc13Folder(t, true)
	st, moved, err := openStore(t.Context(), cfg, rc13Now, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	if want := filepath.Join(cfg.Paths.Data, "rc13-20261218T093000Z"); moved != want {
		t.Fatalf("moved to %q, want %q", moved, want)
	}
	where(t, moved, true, "fibre-recorder.db", "events/jetstream/stream", "fibre-recorder.sock", "backups/fibre-recorder-20261217T030000Z.events")
	where(t, cfg.Paths.Data, false, "events", "fibre-recorder.sock", "backups", rc13Moving)
	where(t, cfg.Paths.Data, true, "admin-token", "fibre-recorder.db") // a new one
}

func TestOpenStoreKeepsThisLinesDatabase(t *testing.T) {
	cfg := rc13Folder(t, false)
	before := serverID(t, cfg)
	st, moved, err := openStore(t.Context(), cfg, rc13Now, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	where(t, moved, true, "events/jetstream/stream", "fibre-recorder.sock")
	where(t, moved, false, "fibre-recorder.db", "backups")
	where(t, cfg.Paths.Data, true, "backups/fibre-recorder-20261217T030000Z.events")
	if after := serverID(t, cfg); after != before {
		t.Errorf("server id %s, then %s: the database was replaced", before, after)
	}
}

func TestOpenStoreFinishesAnInterruptedSetAside(t *testing.T) {
	cfg := rc13Folder(t, true)
	// A crash after the backups had moved.
	old := filepath.Join(cfg.Paths.Data, "rc13-20261218T080000Z")
	if err := os.WriteFile(filepath.Join(cfg.Paths.Data, rc13Moving), []byte("rc13-20261218T080000Z\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(cfg.BackupDir(), filepath.Join(old, "backups")); err != nil {
		t.Fatal(err)
	}

	st, moved, err := openStore(t.Context(), cfg, rc13Now, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	if moved != old {
		t.Fatalf("moved to %q, want %q", moved, old)
	}
	where(t, old, true, "fibre-recorder.db", "events", "fibre-recorder.sock", "backups")
	where(t, cfg.Paths.Data, false, rc13Moving, "rc13-20261218T093000Z")
}

func TestOpenStoreLeavesOthers(t *testing.T) {
	cfg := config.Defaults("linux", "")
	cfg.Paths.Data = t.TempDir()
	for range 2 { // a first start, then this line's own database
		st, moved, err := openStore(t.Context(), cfg, time.Now(), slog.New(slog.DiscardHandler))
		if err != nil || moved != "" {
			t.Fatalf("moved %q, %v", moved, err)
		}
		st.Close()
	}
}

func serverID(t *testing.T, cfg config.Config) string {
	t.Helper()
	st, err := store.OpenExisting(t.Context(), cfg.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	id, err := st.ServerID(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return id
}
