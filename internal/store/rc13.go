package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// rc.13 kept recordings, people and devices in an event log next to the
// database, and its migrations 007 and 008 dropped their tables (decisions
// 44 to 48). Decision 49 took that back. This binary can't read what rc.13
// kept, so a data folder of rc.13's is set aside and the server starts fresh.
const (
	rc13Events = "events"              // the event log's folder in the data folder
	rc13Socket = "fibre-recorder.sock" // the running server's control socket
)

// rc13Migrations are rc.13's own. Migrations of this line skip them.
var rc13Migrations = []int{7, 8}

// SetAsideRC13 moves what rc.13 left in the data folder of the database at
// path into a folder rc13-<time> next to it: the database with its WAL, the
// event log, the socket and the backups folder, whose snapshots are rc.13's
// too. The admin token stays. It returns the new folder, or "" if the data
// folder isn't rc.13's.
func SetAsideRC13(ctx context.Context, path, backupDir string, now time.Time) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	data := filepath.Dir(path)
	found, err := isRC13(ctx, path, data)
	if err != nil || !found {
		return "", err
	}
	dest := filepath.Join(data, "rc13-"+now.UTC().Format("20060102T150405Z"))
	if err := os.Mkdir(dest, 0o700); err != nil {
		return "", err
	}
	for _, p := range []string{path, path + "-wal", path + "-shm", filepath.Join(data, rc13Events), filepath.Join(data, rc13Socket), backupDir} {
		err := os.Rename(p, filepath.Join(dest, filepath.Base(p)))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("set aside rc.13's %s: %w", filepath.Base(p), err)
		}
	}
	return dest, nil
}

// isRC13 reports whether rc.13 used the data folder: its event log is there,
// or its migrations are in the database.
func isRC13(ctx context.Context, path, data string) (bool, error) {
	if _, err := os.Stat(filepath.Join(data, rc13Events)); err == nil {
		return true, nil
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	s, err := connect(ctx, path, "mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return false, err
	}
	defer s.Close()
	var n int
	err = s.db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations'`).Scan(&n)
	if err != nil || n == 0 {
		return false, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations WHERE version IN (?, ?)`, rc13Migrations[0], rc13Migrations[1]).Scan(&n)
	return n > 0, err
}
