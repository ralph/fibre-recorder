package store

import (
	"context"
	"errors"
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
		if release, ok := retired[v]; ok {
			return nil, fmt.Errorf("migration %q: version %d was %s's, use a later one", e.Name(), v, release)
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

// appliedVersions reads the migration ledger: nil for an empty database
// without one, an error for a database that holds other tables.
func (s *Store) appliedVersions(ctx context.Context) (map[int]bool, error) {
	var hasLedger bool
	var objects int
	if err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FILTER (WHERE name = 'schema_migrations'), count(*) FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%'`).Scan(&hasLedger, &objects); err != nil {
		return nil, err
	}
	if !hasLedger {
		if objects > 0 {
			return nil, errNoLedger
		}
		return nil, nil
	}
	applied := map[int]bool{}
	rows, err := s.db.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		applied[v] = true
	}
	return applied, rows.Err()
}

// retired are migrations of a release that was taken back. Their numbers
// stay unused. rc.13 kept recordings, people and devices in an event log and
// dropped their tables (decisions 44 to 48, taken back by decision 49).
var retired = map[int]string{7: "rc.13", 8: "rc.13"}

// errNoLedger means the database holds tables but no migration history.
var errNoLedger = errors.New("the database has tables but no fibre-recorder migration history: is it another program's file?")

// ErrRetiredSchema means a release that was taken back made the database.
// The server sets such a data folder aside and starts fresh.
var ErrRetiredSchema = errors.New("a release that was taken back made this database")

// retiredBy returns the release that was taken back and made the database,
// or "".
func retiredBy(applied map[int]bool) string {
	for v := range applied {
		if release, ok := retired[v]; ok {
			return release
		}
	}
	return ""
}

// pendingMigrations is what all adds to applied. A version in applied that
// all doesn't have means a newer binary made the database: an error.
func pendingMigrations(all []migration, applied map[int]bool) ([]migration, error) {
	if release := retiredBy(applied); release != "" {
		return nil, fmt.Errorf("%w: %s used this data folder; start the server once and it sets the folder aside", ErrRetiredSchema, release)
	}
	known := map[int]bool{}
	var pending []migration
	for _, m := range all {
		known[m.version] = true
		if !applied[m.version] {
			pending = append(pending, m)
		}
	}
	for v := range applied {
		if !known[v] {
			return nil, fmt.Errorf("database schema version %d is newer than this fibre-recorder knows: use a newer release or restore a snapshot", v)
		}
	}
	return pending, nil
}

func (s *Store) migrate(ctx context.Context, fsys fs.FS, backupDir string) error {
	all, err := loadMigrations(fsys)
	if err != nil {
		return err
	}
	// Nothing is written before the snapshot below: the ledger is created in
	// the migration transaction.
	applied, err := s.appliedVersions(ctx)
	if err != nil {
		return err
	}
	pending, err := pendingMigrations(all, applied)
	if err != nil || len(pending) == 0 {
		return err
	}
	if applied != nil { // an existing database: keep a copy before changing it
		name := fmt.Sprintf("pre-migration-%03d-%s.db", pending[0].version, time.Now().UTC().Format("20060102T150405Z"))
		if err := s.Snapshot(ctx, filepath.Join(backupDir, name)); err != nil {
			return fmt.Errorf("snapshot before migration: %w", err)
		}
	}
	return s.apply(ctx, pending)
}

// checkCurrent fails unless the database has exactly the migrations in fsys:
// tools that write must not run against another version's schema.
func (s *Store) checkCurrent(ctx context.Context, fsys fs.FS) error {
	all, err := loadMigrations(fsys)
	if err != nil {
		return err
	}
	applied, err := s.appliedVersions(ctx)
	if err != nil {
		return err
	}
	pending, err := pendingMigrations(all, applied)
	if err != nil {
		return err
	}
	if len(pending) > 0 {
		return fmt.Errorf("database schema lacks migration %03d_%s: start the matching server once, then retry", pending[0].version, pending[0].name)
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
	now := Time(time.Now())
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
