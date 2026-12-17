// Package backup makes daily snapshots of the database and the event log,
// and keeps the newest few.
package backup

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"fibre-recorder/internal/clock"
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
func (b Both) Snapshot(ctx context.Context, dest string) error {
	events := EventsPath(dest)
	if err := writeNew(events, func(w io.Writer) error { return b.Events.Snapshot(ctx, w) }); err != nil {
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

// writeNew writes path through write, all or nothing, and never replaces
// it: then the error is fs.ErrExist.
func writeNew(path string, write func(io.Writer) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = write(f)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Link(f.Name(), path)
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
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if _, ok := parse(e.Name()); ok && e.Type().IsRegular() {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names) // the time stamp sorts chronologically
	return names, nil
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
	names, err := snapshots(dir)
	if err != nil {
		return err
	}
	excess := len(names) - keep
	for _, n := range names {
		if excess <= 0 {
			break
		}
		if n == protect {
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
	return removeLoneEvents(dir)
}

func removeLoneEvents(dir string) error {
	names, err := snapshots(dir)
	if err != nil || len(names) == 0 {
		return err
	}
	oldest := EventsPath(names[0])
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		n := e.Name()
		if _, ok := parse(strings.TrimSuffix(n, eventsSuffix) + suffix); ok && strings.HasSuffix(n, eventsSuffix) && n < oldest {
			if err := os.Remove(filepath.Join(dir, n)); err != nil {
				return err
			}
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
