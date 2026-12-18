package store

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

// retiredDatabase makes a database as rc.13 left it: with its migrations.
func retiredDatabase(t *testing.T) (path, backups string) {
	t.Helper()
	dir := t.TempDir()
	path, backups = filepath.Join(dir, "fibre-recorder.db"), filepath.Join(dir, "backups")
	s, err := Open(t.Context(), path, backups)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for v := range retired {
		if _, err := s.DB().Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (?, 'x')`, v); err != nil {
			t.Fatal(err)
		}
	}
	return path, backups
}

func TestRetiredSchema(t *testing.T) {
	path, backups := retiredDatabase(t)
	if _, err := Open(t.Context(), path, backups); !errors.Is(err, ErrRetiredSchema) || !strings.Contains(err.Error(), "rc.13") {
		t.Errorf("Open: %v", err)
	}
	if _, err := OpenCurrent(t.Context(), path); !errors.Is(err, ErrRetiredSchema) {
		t.Errorf("OpenCurrent: %v", err)
	}
	if _, err := OpenExisting(t.Context(), path); !errors.Is(err, ErrRetiredSchema) {
		t.Errorf("OpenExisting: %v", err)
	}
}

func TestRetiredMigrationNumbersStayFree(t *testing.T) {
	_, err := open(t.Context(), filepath.Join(t.TempDir(), "x.db"), t.TempDir(),
		fstest.MapFS{"007_again.sql": {Data: []byte(`SELECT 1;`)}})
	if err == nil || !strings.Contains(err.Error(), "rc.13") {
		t.Fatalf("got %v", err)
	}
}
