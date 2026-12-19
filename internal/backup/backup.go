// Package backup makes daily database snapshots and keeps the newest few.
package backup

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ralph/fibre-recorder/internal/clock"
)

const (
	prefix = "fibre-recorder-"
	suffix = ".db"
	layout = "20060102T150405Z"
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

// Rotate deletes the oldest daily snapshots so that keep remain. It never
// deletes protect (the snapshot just written), even if a clock that was once
// ahead left newer-looking names.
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
		excess--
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
