package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"fibre-recorder/internal/config"
	"fibre-recorder/internal/store"
)

// rc.13 kept recordings, people and devices in an event log in the data
// folder, next to a database whose tables for them it dropped (decisions 44
// to 48). Decision 49 took that back. This binary can't read what rc.13 kept.
const (
	rc13Events = "events"              // the event log's folder
	rc13Socket = "fibre-recorder.sock" // the running server's control socket
)

// openStore opens the database. If rc.13 used the data folder, it first moves
// what rc.13 left into rc13-<time> and starts fresh, and returns that folder.
func openStore(ctx context.Context, cfg config.Config, now time.Time) (*store.Store, string, error) {
	if _, err := os.Stat(filepath.Join(cfg.Paths.Data, rc13Events)); err != nil {
		st, err := store.Open(ctx, cfg.DatabasePath(), cfg.BackupDir())
		if !errors.Is(err, store.ErrRetiredSchema) {
			return st, "", err
		}
	}
	moved, err := setAsideRC13(cfg, now)
	if err != nil {
		return nil, "", err
	}
	st, err := store.Open(ctx, cfg.DatabasePath(), cfg.BackupDir())
	return st, moved, err
}

// setAsideRC13 moves the database with its WAL (the WAL first, so that a
// crash never leaves it next to a new database), the event log, the socket
// and the backups folder, whose snapshots are rc.13's too, into a new folder
// rc13-<time> in the data folder. The admin token and the recordings' files
// stay.
func setAsideRC13(cfg config.Config, now time.Time) (string, error) {
	data, db := cfg.Paths.Data, cfg.DatabasePath()
	dest := filepath.Join(data, "rc13-"+now.UTC().Format("20060102T150405Z"))
	if err := os.Mkdir(dest, 0o700); err != nil {
		return "", err
	}
	for _, p := range []string{db + "-wal", db + "-shm", db, filepath.Join(data, rc13Events), filepath.Join(data, rc13Socket), cfg.BackupDir()} {
		err := os.Rename(p, filepath.Join(dest, filepath.Base(p)))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("set aside rc.13's %s: %w", filepath.Base(p), err)
		}
	}
	return dest, nil
}
