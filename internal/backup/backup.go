// Package backup makes daily snapshots of the database and the event log,
// and keeps the newest few.
package backup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/fsutil"
)

const (
	prefix = "fibre-recorder-"
	suffix = ".db"
	// eventsSuffix is the event log's snapshot next to the database's.
	eventsSuffix = ".events"
	layout       = "20060102T150405Z"
	// Interval between daily snapshots.
	Interval = 24 * time.Hour
	// retryAfter is the wait after a failed snapshot.
	retryAfter = time.Hour
)

// Snapshotter writes a consistent copy of the database to dest.
type Snapshotter interface {
	Snapshot(ctx context.Context, dest string) error
}

// Name is the file name of a daily snapshot taken at t.
func Name(t time.Time) string { return prefix + t.UTC().Format(layout) + suffix }

// EventsPath is the event log's snapshot that goes with the database's at
// path.
func EventsPath(path string) string { return strings.TrimSuffix(path, suffix) + eventsSuffix }

// Events writes a snapshot of the event log.
type Events interface {
	Snapshot(ctx context.Context, w io.Writer) error
}

// Both takes a snapshot of the event log and then one of the database, with
// the same time stamp: a database snapshot is there only once the event
// log's is, too.
type Both struct {
	DB     Snapshotter
	Events Events
}

// Snapshot writes the database's snapshot to dest and the event log's next
// to it (EventsPath).
func (b *Both) Snapshot(ctx context.Context, dest string) error {
	if _, err := os.Lstat(dest); err == nil {
		return &fs.PathError{Op: "create", Path: dest, Err: fs.ErrExist}
	}
	events := EventsPath(dest)
	// One without its database is what a crash left: it goes.
	if err := os.Remove(events); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var buf bytes.Buffer // a few MB for years of recordings
	if err := b.Events.Snapshot(ctx, &buf); err != nil {
		return err
	}
	if err := fsutil.WriteNew(events, buf.Bytes()); err != nil {
		return err // fs.ErrExist too: taken this second already
	}
	if err := b.DB.Snapshot(ctx, dest); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			os.Remove(events)
		}
		return err
	}
	return nil
}

func parse(name string) (time.Time, bool) {
	stamp, ok := strings.CutPrefix(name, prefix)
	if !ok {
		return time.Time{}, false
	}
	stamp, ok = strings.CutSuffix(stamp, suffix)
	if !ok {
		return time.Time{}, false
	}
	t, err := time.Parse(layout, stamp)
	return t, err == nil
}

// snapshots lists the daily snapshots in dir, oldest first. Other files
// (such as pre-migration snapshots) are ignored.
func snapshots(dir string) ([]string, error) {
	names, _, err := list(dir)
	return names, err
}

// list lists the daily database snapshots in dir and the event log's, each
// oldest first.
func list(dir string) (dbs, events []string, err error) {
	entries, err := os.ReadDir(dir) // sorted by name, and so by time stamp
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	for _, e := range entries {
		n := e.Name()
		if !e.Type().IsRegular() {
			continue
		}
		if _, ok := parse(n); ok {
			dbs = append(dbs, n)
		} else if base, ok := strings.CutSuffix(n, eventsSuffix); ok {
			if _, ok := parse(base + suffix); ok {
				events = append(events, n)
			}
		}
	}
	return dbs, events, err
}

// Newest returns the time of the newest daily snapshot, or the zero time if
// there is none.
func Newest(dir string) (time.Time, error) {
	names, err := snapshots(dir)
	if err != nil || len(names) == 0 {
		return time.Time{}, err
	}
	t, _ := parse(names[len(names)-1])
	return t, nil
}

// Rotate deletes the oldest daily snapshots so that keep remain, each with
// its event log's. It never deletes protect (the snapshot just written),
// even if a clock that was once ahead left newer-looking names. An event
// log's snapshot older than every database snapshot that is left goes too:
// a crash between the two left it alone.
func Rotate(dir string, keep int, protect string) error {
	dbs, events, err := list(dir)
	if err != nil {
		return err
	}
	var kept []string
	excess := len(dbs) - keep
	for _, n := range dbs {
		if excess <= 0 || n == protect {
			kept = append(kept, n)
			continue
		}
		if err := os.Remove(filepath.Join(dir, n)); err != nil {
			return err
		}
		if err := os.Remove(EventsPath(filepath.Join(dir, n))); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		excess--
	}
	if len(kept) == 0 {
		return nil
	}
	oldest := EventsPath(kept[0])
	for _, n := range events {
		if n >= oldest {
			break
		}
		if err := os.Remove(filepath.Join(dir, n)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// NextDue is how long to wait before the next daily snapshot.
func NextDue(newest, now time.Time) time.Duration {
	if newest.IsZero() || newest.After(now) { // none yet, or the clock was ahead then
		return 0
	}
	return max(newest.Add(Interval).Sub(now), 0)
}

// Once takes a snapshot now and, if keep > 0, rotates. It returns the path.
func Once(ctx context.Context, clk clock.Clock, s Snapshotter, dir string, keep int) (string, error) {
	// One at a time in a process, rotation included: the daily snapshot and
	// one asked for through the socket may meet. A second one in the same
	// second finds the first complete.
	onceMu.Lock()
	defer onceMu.Unlock()
	dest := filepath.Join(dir, Name(clk.Now()))
	if err := s.Snapshot(ctx, dest); errors.Is(err, fs.ErrExist) {
		return dest, nil // taken this second already, e.g. by the server and `fibre-recorder backup` at once
	} else if err != nil {
		return "", err
	}
	if keep > 0 {
		if err := Rotate(dir, keep, filepath.Base(dest)); err != nil {
			return dest, err
		}
	}
	return dest, nil
}

var onceMu sync.Mutex

// Run takes a snapshot whenever the newest one is a day old, until ctx ends.
// keep is read before each snapshot, so a config reload takes effect; while
// it returns 0, daily snapshots are off.
func Run(ctx context.Context, clk clock.Clock, s Snapshotter, dir string, keep func() int, log *slog.Logger) {
	newest, err := Newest(dir)
	if err != nil {
		log.Error("backup: reading snapshots", "err", err)
	}
	wait := NextDue(newest, clk.Now())
	for {
		select {
		case <-ctx.Done():
			return
		case <-clk.After(wait):
		}
		k := keep()
		if k == 0 {
			wait = Interval
			continue
		}
		path, err := Once(ctx, clk, s, dir, k)
		if err != nil {
			log.Error("backup: snapshot failed", "err", err)
			wait = retryAfter
			if path != "" { // the snapshot exists; only rotating failed
				wait = Interval
			}
			continue
		}
		log.Info("backup: snapshot written", "file", filepath.Base(path))
		wait = Interval
	}
}
