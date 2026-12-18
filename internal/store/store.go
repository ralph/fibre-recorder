// Package store owns the SQLite database: opening, migrations and snapshots.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sync"

	"github.com/google/uuid"
	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

//go:embed migrations/*.sql
var migrations embed.FS

// Store is the open database.
type Store struct {
	db  *sql.DB
	dsn string

	mu     sync.Mutex
	writer *sql.DB
}

// Open opens (or creates) the database at path and applies pending
// migrations. Before migrating an existing database it writes a snapshot to
// backupDir.
func Open(ctx context.Context, path, backupDir string) (*Store, error) {
	return open(ctx, path, backupDir, migrationsFS())
}

// migrationsFS is the embedded migrations folder.
func migrationsFS() fs.FS {
	sub, err := fs.Sub(migrations, "migrations")
	if err != nil {
		panic(err) // a constant, valid name
	}
	return sub
}

// existingPath makes path absolute (the driver takes a file: URI, where a
// relative path would read as a host name) and checks that it exists.
func existingPath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(path); err != nil {
		return "", fmt.Errorf("no database at %s (start the server once first): %w", path, err)
	}
	return path, nil
}

// OpenExisting opens the database at path as it is, without creating or
// migrating it: for tools such as `fibre-recorder backup` that must not
// change the schema.
func OpenExisting(ctx context.Context, path string) (*Store, error) {
	path, err := existingPath(path)
	if err != nil {
		return nil, err
	}
	// Read-only: SQLite never creates, converts or writes the file.
	s, err := connect(ctx, path, "mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	// Other programs' files may be read, but not a retired release's.
	applied, err := s.appliedVersions(ctx)
	if err == nil {
		if release := retiredBy(applied); release != "" {
			err = fmt.Errorf("%w: %s used this data folder; start the server once and it sets the folder aside", ErrRetiredSchema, release)
		}
	}
	if err != nil && !errors.Is(err, errNoLedger) {
		s.Close()
		return nil, err
	}
	return s, nil
}

// OpenCurrent opens the existing database at path for writing, without
// migrating it, and only if its schema is exactly this binary's: for
// commands such as `fibre-recorder pair` that run next to the server.
func OpenCurrent(ctx context.Context, path string) (*Store, error) {
	return openCurrent(ctx, path, migrationsFS())
}

func openCurrent(ctx context.Context, path string, fsys fs.FS) (*Store, error) {
	path, err := existingPath(path)
	if err != nil {
		return nil, err
	}
	// No journal_mode change, no creation: the file may not be ours yet.
	s, err := connect(ctx, path, toolParams)
	if err != nil {
		return nil, err
	}
	if err := s.checkCurrent(ctx, fsys); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func open(ctx context.Context, path, backupDir string, fsys fs.FS) (*Store, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	s, err := connect(ctx, path, serverParams)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		s.Close()
		return nil, err
	}
	if err := s.migrate(ctx, fsys, backupDir); err != nil {
		s.Close()
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO meta (key, value) VALUES ('server_id', ?) ON CONFLICT (key) DO NOTHING`,
		uuid.Must(uuid.NewV7()).String()); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// serverParams are the server's connection settings.
// journal_size_limit trims the WAL back to 256 KB after a checkpoint, so the
// data folder doesn't keep megabytes of old WAL (decision 49).
const serverParams = "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_pragma=journal_size_limit(262144)&_txlock=immediate"

// toolParams are for CLI tools that write to the server's database.
const toolParams = "mode=rw&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_txlock=immediate"

// connect opens path (absolute) with the given URI parameters.
func connect(ctx context.Context, path, params string) (*Store, error) {
	dsn := (&url.URL{Scheme: "file", Path: path, RawQuery: params}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("open database: %w", err)
	}
	return &Store{db: db, dsn: dsn}, nil
}

// Close closes the database.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writer != nil {
		s.writer.Close()
	}
	return s.db.Close()
}

// Writer is a handle with one connection, for a package whose transactions
// come one after the other and read much of the same: SQLite keeps a
// connection's cache only until another connection writes, so on its own
// connection the next transaction finds the pages it read last time
// (decision 49).
func (s *Store) Writer(ctx context.Context) (*sql.DB, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writer != nil {
		return s.writer, nil
	}
	db, err := sql.Open("sqlite", s.dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // and it's kept: idle connections stay by default
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("open database: %w", err)
	}
	s.writer = db
	return db, nil
}

// DB is the handle for packages that own their own tables.
func (s *Store) DB() *sql.DB { return s.db }

// Ping checks that the database answers.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// ServerID is this installation's stable id, made on first start.
func (s *Store) ServerID(ctx context.Context) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'server_id'`).Scan(&id)
	return id, err
}

// Snapshot writes a consistent copy of the live database to dest. It is safe
// while the server runs and while other snapshots are written: each writes
// its own temporary file, and dest appears only when complete. If dest
// exists, the error wraps fs.ErrExist.
func (s *Store) Snapshot(ctx context.Context, dest string) error {
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(dest)+".*.tmp") // 0600
	if err != nil {
		return err
	}
	tmp := f.Name()
	f.Close()
	defer os.Remove(tmp)
	// VACUUM INTO accepts an existing empty file.
	if _, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, tmp); err != nil {
		return fmt.Errorf("snapshot: %w", err)
	}
	if err := os.Link(tmp, dest); err != nil { // never replaces an existing snapshot
		return fmt.Errorf("snapshot: %w", err)
	}
	return nil
}
