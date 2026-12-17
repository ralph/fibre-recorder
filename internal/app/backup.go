package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"fibre-recorder/internal/backup"
	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/config"
	"fibre-recorder/internal/control"
	"fibre-recorder/internal/events"
	"fibre-recorder/internal/fsutil"
	"fibre-recorder/internal/store"
)

// Backup takes a snapshot of the database and the event log now and
// returns the database snapshot's path. A running server takes it, through
// its socket; without one, Backup takes it itself.
func Backup(ctx context.Context, o Options) (string, error) {
	cfg, err := LoadConfig(o)
	if err != nil {
		return "", err
	}
	path, err := control.Backup(ctx, cfg.SocketPath())
	if !errors.Is(err, control.ErrNoServer) {
		return path, err
	}
	unlock, err := lockStopped(cfg)
	if err != nil {
		return "", err
	}
	defer unlock()
	st, err := store.OpenExisting(ctx, cfg.DatabasePath())
	if err != nil {
		return "", err
	}
	defer st.Close()
	ev, err := events.Open(ctx, events.Options{Dir: cfg.EventsDir(), Sync: cfg.Storage.Sync.Duration})
	if err != nil {
		return "", hint(err)
	}
	defer ev.Close()
	return backup.Once(ctx, clock.Real{}, backup.Both{DB: st, Events: ev}, cfg.BackupDir(), cfg.Backup.Keep)
}

// lockStopped takes the data folder's lock for a command that may only run
// while no server does.
func lockStopped(cfg config.Config) (func(), error) {
	unlock, err := fsutil.Lock(cfg.LockPath())
	switch {
	case errors.Is(err, fsutil.ErrLocked):
		return nil, fmt.Errorf("a server is running with the data folder %s, but doesn't answer on %s", cfg.Paths.Data, cfg.SocketPath())
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("no data folder at %s (start the server once first)", cfg.Paths.Data)
	case err != nil:
		return nil, hint(err)
	}
	return unlock, nil
}

// Restore puts a snapshot of the database and the event log in place of
// both, while the server is stopped. snapshot is a database snapshot, by
// path or by its name in the backups folder; its event log's snapshot goes
// with it. A database snapshot without one, such as the copy taken before an
// update changed the database, leaves the event log as it is. If Restore
// fails, what was there stays.
func Restore(ctx context.Context, o Options, snapshot string, out io.Writer) error {
	cfg, err := LoadConfig(o)
	if err != nil {
		return err
	}
	snapshot = strings.TrimSuffix(snapshot, ".events")
	if !strings.HasSuffix(snapshot, ".db") {
		snapshot += ".db"
	}
	if _, err := os.Stat(snapshot); errors.Is(err, fs.ErrNotExist) && !strings.ContainsRune(snapshot, os.PathSeparator) {
		snapshot = filepath.Join(cfg.BackupDir(), snapshot)
	}
	unlock, err := fsutil.Lock(cfg.LockPath())
	switch {
	case errors.Is(err, fsutil.ErrLocked):
		return errors.New("stop the server first")
	case err != nil:
		return hint(err)
	}
	defer unlock()

	// Is it a database this recorder can open?
	st, err := store.OpenExisting(ctx, snapshot)
	if err != nil {
		return err
	}
	_, err = st.ServerID(ctx)
	st.Close()
	if err != nil {
		return fmt.Errorf("%s: %w", snapshot, err)
	}

	// The event log first, into a folder of its own, so that a snapshot
	// that fails leaves the current one.
	restoring := cfg.EventsDir() + ".restoring"
	if err := os.RemoveAll(restoring); err != nil {
		return err
	}
	defer os.RemoveAll(restoring)
	if f, err := os.Open(backup.EventsPath(snapshot)); errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(out, "%s has no event log next to it: the event log stays as it is\n", filepath.Base(snapshot))
	} else if err != nil {
		return err
	} else {
		err := restoreEvents(ctx, cfg, restoring, f)
		f.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", backup.EventsPath(snapshot), err)
		}
	}

	// Then the database: a copy next to it, renamed into place.
	db := cfg.DatabasePath()
	if err := copyFile(snapshot, db+".restoring"); err != nil {
		return hint(err)
	}
	defer os.Remove(db + ".restoring")
	for _, f := range []string{db + "-wal", db + "-shm"} { // they belong to the database that goes
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return hint(err)
		}
	}
	if err := os.Rename(db+".restoring", db); err != nil {
		return hint(err)
	}
	if _, err := os.Stat(restoring); err == nil {
		if err := os.RemoveAll(cfg.EventsDir()); err != nil {
			return hint(err)
		}
		if err := os.Rename(restoring, cfg.EventsDir()); err != nil {
			return hint(err)
		}
	}
	fmt.Fprintf(out, "restored %s\n", filepath.Base(snapshot))
	return nil
}

func restoreEvents(ctx context.Context, cfg config.Config, dir string, r io.Reader) error {
	ev, err := events.Open(ctx, events.Options{Dir: dir, Sync: cfg.Storage.Sync.Duration})
	if err != nil {
		return err
	}
	defer ev.Close()
	return ev.Restore(ctx, r)
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}
