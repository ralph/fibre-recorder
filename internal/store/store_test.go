package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

func TestOpenCreatesDatabase(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "data", "fibre-recorder.db")
	s, err := Open(t.Context(), path, filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	var mode string
	if err := s.DB().QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Errorf("journal_mode = %q, %v; want wal", mode, err)
	}
	id, err := s.ServerID(t.Context())
	if err != nil || len(id) != 36 {
		t.Fatalf("server id %q, %v", id, err)
	}
	s.Close()
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("database mode = %v, want 0600", fi.Mode().Perm())
	}

	s, err = Open(t.Context(), path, filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if again, _ := s.ServerID(t.Context()); again != id {
		t.Errorf("server id changed on reopen: %q → %q", id, again)
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "backups")); len(entries) != 0 {
		t.Errorf("no migration pending, but %d snapshot(s) written", len(entries))
	}
}

func TestOpenRelativePath(t *testing.T) {
	t.Chdir(t.TempDir())
	s, err := Open(t.Context(), filepath.Join(".dev", "config", "fibre-recorder.db"), filepath.Join(".dev", "config", "backups"))
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := os.Stat(filepath.Join(".dev", "config", "fibre-recorder.db")); err != nil {
		t.Error(err)
	}
}

func TestMigrationSnapshotAndRollback(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "fr.db")
	backups := filepath.Join(dir, "backups")
	v1 := fstest.MapFS{"001_init.sql": {Data: []byte(`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);`)}}
	s, err := open(ctx, path, backups, v1)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()

	broken := fstest.MapFS{
		"001_init.sql":  v1["001_init.sql"],
		"002_good.sql":  {Data: []byte(`CREATE TABLE a (x INTEGER);`)},
		"003_wrong.sql": {Data: []byte(`CREATE TABLE b (x INTEGER); NOT SQL;`)},
	}
	_, err = open(ctx, path, backups, broken)
	if err == nil || !strings.Contains(err.Error(), "003_wrong") {
		t.Fatalf("want error naming 003_wrong, got %v", err)
	}
	entries, _ := os.ReadDir(backups)
	if len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "pre-migration-002-") {
		t.Fatalf("want one pre-migration-002 snapshot, got %v", entries)
	}

	s, err = open(ctx, path, backups, v1)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var versions []int
	rows, _ := s.DB().Query(`SELECT version FROM schema_migrations ORDER BY version`)
	for rows.Next() {
		var v int
		rows.Scan(&v)
		versions = append(versions, v)
	}
	rows.Close()
	if len(versions) != 2 || versions[1] != 2 {
		t.Errorf("applied versions = %v, want [1 2] (002 kept, 003 rolled back)", versions)
	}
	var n int
	s.DB().QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = 'b'`).Scan(&n)
	if n != 0 {
		t.Error("table b from the failed migration exists")
	}
}

func TestBadMigrationName(t *testing.T) {
	_, err := open(context.Background(), filepath.Join(t.TempDir(), "x.db"), t.TempDir(),
		fstest.MapFS{"init.sql": {Data: []byte(`SELECT 1;`)}})
	if err == nil || !strings.Contains(err.Error(), "NNN_name.sql") {
		t.Fatalf("got %v", err)
	}
}

func TestSnapshot(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(t.Context(), filepath.Join(dir, "fr.db"), filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dest := filepath.Join(dir, "backups", "copy.db")
	if err := s.Snapshot(t.Context(), dest); err != nil {
		t.Fatal(err)
	}
	if err := s.Snapshot(t.Context(), dest); err == nil {
		t.Error("second snapshot to the same name should fail")
	}
	copyStore, err := Open(t.Context(), dest, filepath.Join(dir, "other"))
	if err != nil {
		t.Fatal(err)
	}
	defer copyStore.Close()
	a, _ := s.ServerID(t.Context())
	b, _ := copyStore.ServerID(t.Context())
	if a != b {
		t.Errorf("snapshot server id %q, want %q", b, a)
	}
}
