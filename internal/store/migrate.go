package store

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

type migration struct {
	version int
	name    string
	sql     string
}

// loadMigrations reads NNN_name.sql files, sorted by version.
func loadMigrations(fsys fs.FS) ([]migration, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}
	var out []migration
	for _, e := range entries {
		base, isSQL := strings.CutSuffix(e.Name(), ".sql")
		num, rest, ok := strings.Cut(base, "_")
		v, err := strconv.Atoi(num)
		if !ok || err != nil || !isSQL {
			return nil, fmt.Errorf("migration %q: name must be NNN_name.sql", e.Name())
		}
		body, err := fs.ReadFile(fsys, e.Name())
		if err != nil {
			return nil, err
		}
		out = append(out, migration{v, rest, string(body)})
	}
	slices.SortFunc(out, func(a, b migration) int { return a.version - b.version })
	for i := 1; i < len(out); i++ {
		if out[i].version == out[i-1].version {
			return nil, fmt.Errorf("two migrations with version %d", out[i].version)
		}
	}
	return out, nil
}

// newest is the highest migration version in fsys.
func newest(all []migration) int {
	if len(all) == 0 {
		return 0
	}
	return all[len(all)-1].version
}

// appliedVersions reads the migration ledger. A database without one gives
// (nil, false) when it is empty and an error when it holds other tables.
func (s *Store) appliedVersions(ctx context.Context) (map[int]bool, bool, error) {
	var hasLedger bool
	var objects int
	if err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FILTER (WHERE name = 'schema_migrations'), count(*) FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%'`).Scan(&hasLedger, &objects); err != nil {
		return nil, false, err
	}
	if !hasLedger {
		if objects > 0 {
			return nil, false, fmt.Errorf("the database has tables but no fibre-recorder migration history: is it another program's file?")
		}
		return nil, false, nil
	}
	applied := map[int]bool{}
	rows, err := s.db.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			return nil, false, err
		}
		applied[v] = true
	}
	return applied, true, rows.Err()
}

func (s *Store) migrate(ctx context.Context, fsys fs.FS, backupDir string) error {
	all, err := loadMigrations(fsys)
	if err != nil {
		return err
	}
	// Nothing is written before the snapshot below: the ledger is created in
	// the migration transaction.
	applied, hasLedger, err := s.appliedVersions(ctx)
	if err != nil {
		return err
	}
	if !hasLedger {
		return s.apply(ctx, all)
	}
	known := newest(all)
	for v := range applied {
		if v > known {
			return fmt.Errorf("database schema version %d is newer than this fibre-recorder knows (%d): use a newer release or restore a snapshot", v, known)
		}
	}

	var pending []migration
	for _, m := range all {
		if !applied[m.version] {
			pending = append(pending, m)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	// An existing database: keep a copy before changing it.
	name := fmt.Sprintf("pre-migration-%03d-%s.db", pending[0].version, time.Now().UTC().Format("20060102T150405Z"))
	if err := s.Snapshot(ctx, filepath.Join(backupDir, name)); err != nil {
		return fmt.Errorf("snapshot before migration: %w", err)
	}
	return s.apply(ctx, pending)
}

// checkCurrent fails unless every migration in fsys is applied and no newer
// one is: tools that write must not run against another version's schema.
func (s *Store) checkCurrent(ctx context.Context, fsys fs.FS) error {
	all, err := loadMigrations(fsys)
	if err != nil {
		return err
	}
	applied, _, err := s.appliedVersions(ctx)
	if err != nil {
		return err
	}
	have := 0
	for v := range applied {
		have = max(have, v)
	}
	if want := newest(all); have != want || len(applied) != len(all) {
		return fmt.Errorf("database schema version %d, but this fibre-recorder needs %d: start the matching server once, then retry", have, want)
	}
	return nil
}

// apply runs all pending migrations in one transaction, so a failed upgrade
// leaves the database exactly as it was.
func (s *Store) apply(ctx context.Context, pending []migration) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL) STRICT`); err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	for _, m := range pending {
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			return fmt.Errorf("migration %03d_%s: %w", m.version, m.name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, m.version, now); err != nil {
			return fmt.Errorf("migration %03d_%s: %w", m.version, m.name, err)
		}
	}
	return tx.Commit()
}
