package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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
	locked := fmt.Sprintf("a server is running with the data folder %s, but doesn't answer on %s", cfg.Paths.Data, cfg.SocketPath())
	if err := control.Fits(cfg.SocketPath()); err != nil {
		locked = "a server is running, but " + err.Error()
	}
	unlock, err := lockStopped(cfg, locked)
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
	return backup.Once(ctx, clock.Real{}, &backup.Both{DB: st, Events: ev}, cfg.BackupDir(), cfg.Backup.Keep)
}

// lockStopped takes the data folder's lock for a command that may only run
// while no server does. locked says what to do if one does.
func lockStopped(cfg config.Config, locked string) (func(), error) {
	unlock, err := fsutil.Lock(cfg.LockPath())
	switch {
	case errors.Is(err, fsutil.ErrLocked):
		return nil, errors.New(locked)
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
	unlock, err := lockStopped(cfg, "stop the server first")
	if err != nil {
		return err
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
	db, err := os.ReadFile(snapshot)
	if err != nil {
		return err
	}

	// Everything new goes next to what is there, and then takes its place.
	live := cfg.DatabasePath()
	moves := []move{
		{"", live + "-wal"}, // they belong to the database that goes
		{"", live + "-shm"},
		{live + ".restoring", live},
	}
	defer os.Remove(live + ".restoring")
	if err := fsutil.ReplaceDurably(live+".restoring", db, 0o600); err != nil {
		return hint(err)
	}
	restoring := cfg.EventsDir() + ".restoring"
	if err := os.RemoveAll(restoring); err != nil {
		return hint(err)
	}
	defer os.RemoveAll(restoring)
	switch err := restoreEvents(ctx, cfg, restoring, backup.EventsPath(snapshot)); {
	case errors.Is(err, fs.ErrNotExist):
		fmt.Fprintf(out, "%s has no event log next to it: the event log stays as it is\n", filepath.Base(snapshot))
	case err != nil:
		return fmt.Errorf("%s: %w", backup.EventsPath(snapshot), err)
	default:
		moves = append(moves, move{restoring, cfg.EventsDir()})
	}
	if err := swap(moves); err != nil {
		return hint(err)
	}
	fsutil.SyncFolder(cfg.Paths.Data)
	fmt.Fprintf(out, "restored %s\n", filepath.Base(snapshot))
	return nil
}

// restoreEvents restores the event log's snapshot at path into dir. Without
// one, the error is fs.ErrNotExist.
func restoreEvents(ctx context.Context, cfg config.Config, dir, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	ev, err := events.Open(ctx, events.Options{Dir: dir, Sync: cfg.Storage.Sync.Duration})
	if err != nil {
		return err
	}
	defer ev.Close()
	return ev.Restore(ctx, f)
}

// move puts next in the place of live. Without next, live only goes.
type move struct{ next, live string }

// swap makes all moves or none. What was live is moved aside first and
// deleted only once every move is made; if one fails, the moves made are
// undone.
func swap(moves []move) error {
	type done struct {
		m             move
		aside, placed bool
	}
	var made []done
	undo := func() {
		for _, d := range slices.Backward(made) {
			if d.placed {
				os.Rename(d.m.live, d.m.next)
			}
			if d.aside {
				os.Rename(d.m.live+".old", d.m.live)
			}
		}
	}
	for _, m := range moves {
		d := done{m: m}
		if err := os.RemoveAll(m.live + ".old"); err != nil {
			undo()
			return err
		}
		err := os.Rename(m.live, m.live+".old")
		d.aside = err == nil
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			undo()
			return err
		}
		if m.next != "" {
			if err := os.Rename(m.next, m.live); err != nil {
				made = append(made, d)
				undo()
				return err
			}
			d.placed = true
		}
		made = append(made, d)
	}
	for _, d := range made {
		if d.aside {
			os.RemoveAll(d.m.live + ".old")
		}
	}
	return nil
}
