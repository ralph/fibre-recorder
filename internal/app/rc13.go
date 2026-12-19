package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ralph/fibre-recorder/internal/config"
	"github.com/ralph/fibre-recorder/internal/fsutil"
	"github.com/ralph/fibre-recorder/internal/store"
)

// rc.13 kept recordings, people and devices in an event log in the data
// folder, next to a database whose tables for them it dropped (decisions 44
// to 48). Decision 49 took that back. This binary can't read what rc.13 kept.
const (
	rc13Events = "events"              // the event log's folder
	rc13Socket = "fibre-recorder.sock" // the running server's control socket
	// rc13Moving names the folder that a set-aside is filling, while it
	// does, so that one interrupted by a crash goes on into the same folder.
	rc13Moving = "rc13-moving"
)

// openStore opens the database.
//
// If rc.13 made the database, it first moves what rc.13 left into a new
// folder rc13-<time> and starts fresh. If the database is this line's but
// rc.13's event log is there too (rc.13's offline backup made one, or an old
// snapshot was put back), only the event log and the socket go there. It
// returns the folder, or "" if nothing moved.
func openStore(ctx context.Context, cfg config.Config, now time.Time, log *slog.Logger) (*store.Store, string, error) {
	data, db := cfg.Paths.Data, cfg.DatabasePath()
	all := []string{ // the database last: while it's there, the next start finishes the job
		cfg.BackupDir(), filepath.Join(data, rc13Events), filepath.Join(data, rc13Socket), db + "-wal", db + "-shm", db,
	}
	var moved string
	if _, err := os.Stat(filepath.Join(data, rc13Moving)); err == nil {
		var err error
		if moved, err = setAside(data, now, all); err != nil {
			return nil, "", err
		}
		log.Warn("finished setting rc.13's files aside", "folder", moved)
	}
	st, err := store.Open(ctx, db, cfg.BackupDir())
	if errors.Is(err, store.ErrRetiredSchema) {
		if moved, err = setAside(data, now, all); err != nil {
			return nil, "", err
		}
		log.Warn("rc.13 made this database; it was set aside with rc.13's event log and backups, and the recorder starts fresh: pair your devices again", "folder", moved)
		st, err = store.Open(ctx, db, cfg.BackupDir())
	}
	if err != nil {
		return nil, moved, err
	}
	if _, err := os.Stat(filepath.Join(data, rc13Events)); err == nil {
		if moved, err = setAside(data, now, all[1:3]); err != nil {
			st.Close()
			return nil, "", err
		}
		log.Warn("rc.13's event log was set aside; the database stays", "folder", moved)
	}
	return st, moved, nil
}

// setAside moves paths into the folder that rc13Moving names, or into a new
// rc13-<time>, and returns that folder. The admin token and the recordings'
// files stay where they are.
func setAside(data string, now time.Time, paths []string) (string, error) {
	mark := filepath.Join(data, rc13Moving)
	name := "rc13-" + now.UTC().Format("20060102T150405Z")
	if b, err := os.ReadFile(mark); err == nil {
		name = strings.TrimSpace(string(b))
	} else if err := fsutil.ReplaceDurably(mark, []byte(name+"\n"), 0o600); err != nil {
		return "", err
	}
	dest := filepath.Join(data, filepath.Base(name))
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return "", err
	}
	for _, p := range paths {
		err := os.Rename(p, filepath.Join(dest, filepath.Base(p)))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("set aside rc.13's %s: %w", filepath.Base(p), err)
		}
	}
	return dest, os.Remove(mark)
}
