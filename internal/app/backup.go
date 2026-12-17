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
	"time"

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
	unlock, err := lockStopped(cfg, notAnswering(cfg))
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

// Busy returns what a restart now would harm (decision 36). A running server
// says it, through its socket. Without one, nothing records.
func Busy(ctx context.Context, o Options) ([]control.Busy, error) {
	cfg, err := LoadConfig(o)
	if err != nil {
		return nil, err
	}
	busy, err := control.AskBusy(ctx, cfg.SocketPath())
	if !errors.Is(err, control.ErrNoServer) {
		return busy, err
	}
	return nil, noServer(cfg)
}

// Pair asks the running server for a pairing code (decision 47). Only a
// running server can take one, so without one there is none.
func Pair(ctx context.Context, o Options) (string, time.Time, error) {
	cfg, err := LoadConfig(o)
	if err != nil {
		return "", time.Time{}, err
	}
	code, expires, err := control.Pair(ctx, cfg.SocketPath())
	if !errors.Is(err, control.ErrNoServer) {
		return code, expires, err
	}
	if err := noServer(cfg); err != nil {
		return "", time.Time{}, err
	}
	return "", time.Time{}, errors.New("no server is running with this data folder: start it, then ask for a code again")
}

// noServer makes sure that no server runs, after its socket didn't answer:
// one that runs, but without a socket, is an error.
func noServer(cfg config.Config) error {
	unlock, err := lockStopped(cfg, notAnswering(cfg))
	if err == nil {
		unlock()
	}
	return err
}

// notAnswering says that a server runs, but has no socket for commands.
func notAnswering(cfg config.Config) string {
	if err := control.Fits(cfg.SocketPath()); err != nil {
		return "a server is running, but " + err.Error()
	}
	return fmt.Sprintf("a server is running with the data folder %s, but doesn't answer on %s", cfg.Paths.Data, cfg.SocketPath())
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
// its name in the backups folder or by a path with a folder; its event log's snapshot goes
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
	if !strings.ContainsRune(snapshot, os.PathSeparator) {
		snapshot = filepath.Join(cfg.BackupDir(), snapshot)
	}
	if same, err := samePath(snapshot, cfg.DatabasePath()); err == nil && same {
		return errors.New("that is the database itself: name a snapshot in the backups folder")
	}
	unlock, err := lockStopped(cfg, "stop the server first")
	if err != nil {
		return err
	}
	defer unlock()

	// What an interrupted restore moved aside stays until somebody looks.
	live := cfg.DatabasePath()
	for _, f := range []string{live + ".old", cfg.EventsDir() + ".old"} {
		if _, err := os.Lstat(f); err == nil {
			return fmt.Errorf("an earlier restore was interrupted: %s is what was there before it; move it back or delete it, then try again", f)
		}
	}

	// A database this recorder can open, copied as SQLite sees it (with
	// what a -wal file next to it holds), next to the live one.
	st, err := store.OpenExisting(ctx, snapshot)
	if err != nil {
		return err
	}
	if _, err := st.ServerID(ctx); err != nil {
		st.Close()
		return fmt.Errorf("%s: %w", snapshot, err)
	}
	os.Remove(live + ".restoring")
	defer os.Remove(live + ".restoring")
	err = st.Snapshot(ctx, live+".restoring")
	st.Close()
	if err == nil {
		err = fsutil.SyncTree(live + ".restoring")
	}
	if err != nil {
		return hint(err)
	}

	// Everything new goes next to what is there, and then takes its place.
	moves := []move{
		{"", live + "-wal"}, // they belong to the database that goes
		{"", live + "-shm"},
		{live + ".restoring", live},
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
	// Synced once at the end, not message by message: the server gives up
	// on a restore that stalls for 5 s.
	ev, err := events.Open(ctx, events.Options{Dir: dir, Sync: time.Hour})
	if err != nil {
		return err
	}
	err = ev.Restore(ctx, f)
	ev.Close()
	if err != nil {
		return err
	}
	return fsutil.SyncTree(dir)
}

// samePath says whether a and b are the same file.
func samePath(a, b string) (bool, error) {
	fa, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	fb, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	return os.SameFile(fa, fb), nil
}

// move puts next in the place of live. Without next, live only goes.
type move struct{ next, live string }

// swap makes all moves or none. What was live is moved aside first and
// deleted only once every move is made; if one fails, the moves made are
// undone. A crash in between leaves the .old files, and Restore refuses to
// go on until somebody has looked at them.
func swap(moves []move) error {
	type done struct {
		m             move
		aside, placed bool
	}
	var made []done
	undo := func(err error) error {
		for _, d := range slices.Backward(made) {
			if d.placed {
				err = errors.Join(err, os.Rename(d.m.live, d.m.next))
			}
			if d.aside {
				err = errors.Join(err, os.Rename(d.m.live+".old", d.m.live))
			}
		}
		return err
	}
	for _, m := range moves {
		d := done{m: m}
		err := os.Rename(m.live, m.live+".old")
		d.aside = err == nil
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return undo(err)
		}
		if m.next != "" {
			if err := os.Rename(m.next, m.live); err != nil {
				made = append(made, d)
				return undo(err)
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
