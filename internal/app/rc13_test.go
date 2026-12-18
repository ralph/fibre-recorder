package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"fibre-recorder/internal/config"
	"fibre-recorder/internal/store"
)

func rc13Config(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Defaults("linux", "")
	cfg.Paths.Data = t.TempDir()
	return cfg
}

// touch writes a file in the data folder, with its folders.
func touch(t *testing.T, cfg config.Config, name string) {
	t.Helper()
	p := filepath.Join(cfg.Paths.Data, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestOpenStoreSetsAsideRC13(t *testing.T) {
	now := time.Date(2026, 12, 18, 9, 30, 0, 0, time.UTC)
	for name, retiredDB := range map[string]bool{"event log": false, "database": true} {
		t.Run(name, func(t *testing.T) {
			cfg := rc13Config(t)
			touch(t, cfg, "admin-token")
			if retiredDB {
				st, err := store.Open(t.Context(), cfg.DatabasePath(), cfg.BackupDir())
				if err != nil {
					t.Fatal(err)
				}
				if _, err := st.DB().Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (7, 'x')`); err != nil {
					t.Fatal(err)
				}
				st.Close()
			} else {
				for _, f := range []string{"events/jetstream/stream", "fibre-recorder.sock", "backups/fibre-recorder-20261217T030000Z.events", "fibre-recorder.db"} {
					touch(t, cfg, f)
				}
			}

			st, moved, err := openStore(t.Context(), cfg, now)
			if err != nil {
				t.Fatal(err)
			}
			st.Close()
			if want := filepath.Join(cfg.Paths.Data, "rc13-20261218T093000Z"); moved != want {
				t.Fatalf("moved to %q, want %q", moved, want)
			}
			kept := []string{"fibre-recorder.db"}
			if !retiredDB {
				kept = append(kept, "events/jetstream/stream", "fibre-recorder.sock", "backups/fibre-recorder-20261217T030000Z.events")
			}
			for _, f := range kept {
				if _, err := os.Stat(filepath.Join(moved, f)); err != nil {
					t.Errorf("%s wasn't set aside: %v", f, err)
				}
			}
			for _, f := range []string{"events", "fibre-recorder.sock", "admin-token", "fibre-recorder.db"} {
				_, err := os.Stat(filepath.Join(cfg.Paths.Data, f))
				if stays := f == "admin-token" || f == "fibre-recorder.db"; stays != (err == nil) {
					t.Errorf("%s in the data folder: %v", f, err)
				}
			}
		})
	}
}

func TestOpenStoreLeavesOthers(t *testing.T) {
	cfg := rc13Config(t)
	for range 2 { // a first start, then this line's own database
		st, moved, err := openStore(t.Context(), cfg, time.Now())
		if err != nil || moved != "" {
			t.Fatalf("moved %q, %v", moved, err)
		}
		st.Close()
	}
}
