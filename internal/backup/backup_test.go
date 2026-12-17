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
	"sync/atomic"
	"testing"
	"time"

	"fibre-recorder/internal/clock"
)

var t0 = time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC)

type fileSnapshotter struct{ made chan string }

func (f fileSnapshotter) Snapshot(_ context.Context, dest string) error {
	file, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // like store: never replaces
	if err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	f.made <- filepath.Base(dest)
	return nil
}

func touch(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRotateKeepsNewestAndIgnoresOtherFiles(t *testing.T) {
	dir := t.TempDir()
	for i := range 5 {
		touch(t, dir, Name(t0.Add(time.Duration(i)*Interval)))
	}
	touch(t, dir, "pre-migration-002-20261201T000000Z.db")
	if err := Rotate(dir, 2, ""); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	want := []string{Name(t0.Add(3 * Interval)), Name(t0.Add(4 * Interval)), "pre-migration-002-20261201T000000Z.db"}
	if len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestNextDue(t *testing.T) {
	if d := NextDue(time.Time{}, t0); d != 0 {
		t.Errorf("no snapshot yet: %v, want 0", d)
	}
	if d := NextDue(t0, t0.Add(20*time.Hour)); d != 4*time.Hour {
		t.Errorf("got %v, want 4h", d)
	}
	if d := NextDue(t0, t0.Add(30*time.Hour)); d != 0 {
		t.Errorf("overdue: got %v, want 0", d)
	}
}

func TestRunSnapshotsDaily(t *testing.T) {
	dir := t.TempDir()
	clk := clock.NewFake(t0)
	snap := fileSnapshotter{made: make(chan string, 4)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		Run(ctx, clk, snap, dir, func() int { return 7 }, slog.New(slog.NewTextHandler(io.Discard, nil)))
		close(done)
	}()

	if got := <-snap.made; got != Name(t0) {
		t.Fatalf("first snapshot %q, want %q", got, Name(t0))
	}
	waitForWaiter(t, clk)
	clk.Advance(Interval - time.Second)
	if n := clk.Waiters(); n != 1 || len(snap.made) != 0 {
		t.Fatalf("before a day passed: %d waiters, %d snapshots; want 1 and 0", n, len(snap.made))
	}
	clk.Advance(time.Second)
	if got := <-snap.made; got != Name(t0.Add(Interval)) {
		t.Fatalf("second snapshot %q", got)
	}
	cancel()
	<-done
}

func TestRunFollowsKeep(t *testing.T) {
	clk := clock.NewFake(t0)
	snap := fileSnapshotter{made: make(chan string, 1)}
	var keep atomic.Int64 // 0: snapshots off, as after a reload with backup.keep = 0
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		Run(ctx, clk, snap, t.TempDir(), func() int { return int(keep.Load()) }, slog.New(slog.NewTextHandler(io.Discard, nil)))
		close(done)
	}()
	waitForWaiter(t, clk) // the first check found keep = 0 and waits a day
	if len(snap.made) != 0 {
		t.Fatal("snapshot taken with keep = 0")
	}
	keep.Store(3)
	clk.Advance(Interval)
	if got := <-snap.made; got != Name(t0.Add(Interval)) {
		t.Fatalf("after keep was turned on: snapshot %q", got)
	}
	cancel()
	<-done
}

func waitForWaiter(t *testing.T, clk *clock.Fake) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for clk.Waiters() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("Run never waited on the clock")
		}
		time.Sleep(time.Millisecond)
	}
}

// countingSnapshotter reports success without writing, so tests can make the
// folder read-only and still reach Rotate.
type countingSnapshotter struct{ calls chan string }

func (c countingSnapshotter) Snapshot(_ context.Context, dest string) error {
	c.calls <- filepath.Base(dest)
	return nil
}

func TestRunWaitsADayWhenOnlyRotateFails(t *testing.T) {
	dir := t.TempDir()
	touch(t, dir, Name(t0.Add(-3*Interval)))
	touch(t, dir, Name(t0.Add(-2*Interval)))
	if err := os.Chmod(dir, 0o500); err != nil { // old snapshots can't be removed
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	clk := clock.NewFake(t0)
	snap := countingSnapshotter{calls: make(chan string, 4)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		Run(ctx, clk, snap, dir, func() int { return 1 }, slog.New(slog.NewTextHandler(io.Discard, nil)))
		close(done)
	}()
	<-snap.calls // the first snapshot "succeeds", rotating fails
	waitForWaiter(t, clk)
	clk.Advance(retryAfter)
	if n := clk.Waiters(); n != 1 || len(snap.calls) != 0 {
		t.Fatalf("an hour after a rotate failure: %d waiters, %d snapshots; want the daily wait, no new snapshot", n, len(snap.calls))
	}
	clk.Advance(Interval - retryAfter)
	<-snap.calls
	cancel()
	<-done
}

func TestOnceSameSecondReturnsExisting(t *testing.T) {
	dir := t.TempDir()
	clk := clock.NewFake(t0)
	snap := fileSnapshotter{made: make(chan string, 2)}
	first, err := Once(context.Background(), clk, snap, dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Once(context.Background(), clk, snap, dir, 0)
	if err != nil || second != first {
		t.Fatalf("second snapshot in the same second: %q, %v; want %q, nil", second, err, first)
	}
}

func TestRotateNeverDeletesTheNewSnapshot(t *testing.T) {
	dir := t.TempDir()
	future := Name(t0.Add(30 * Interval)) // taken while the clock was a month ahead
	now := Name(t0)
	touch(t, dir, future)
	touch(t, dir, now)
	if err := Rotate(dir, 1, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, now)); err != nil {
		t.Error("the snapshot just written was deleted")
	}
	if _, err := os.Stat(filepath.Join(dir, future)); err == nil {
		t.Error("the future-dated snapshot should have gone")
	}
}

func TestNextDueWithAFutureSnapshot(t *testing.T) {
	if d := NextDue(t0.Add(30*Interval), t0); d != 0 {
		t.Errorf("newest snapshot is dated in the future: got %v, want 0", d)
	}
}

type fakeEvents struct{ err error }

func (f fakeEvents) Snapshot(_ context.Context, w io.Writer) error {
	if f.err != nil {
		return f.err
	}
	_, err := io.WriteString(w, "events")
	return err
}

type failingDB struct{}

func (failingDB) Snapshot(context.Context, string) error { return errors.New("disk full") }

func TestBothWritesAPair(t *testing.T) {
	dir := t.TempDir()
	made := make(chan string, 1)
	dest := filepath.Join(dir, Name(t0))
	if err := (&Both{DB: fileSnapshotter{made}, Events: fakeEvents{}}).Snapshot(t.Context(), dest); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "fibre-recorder-20261213T030000Z.events")); err != nil || string(b) != "events" {
		t.Fatalf("events snapshot: %q, %v", b, err)
	}
	if _, err := os.Stat(dest); err != nil {
		t.Fatal(err)
	}
	// The same second again: both are there already, and stay.
	err := (&Both{DB: fileSnapshotter{made}, Events: fakeEvents{}}).Snapshot(t.Context(), dest)
	if !errors.Is(err, fs.ErrExist) {
		t.Fatalf("again: %v", err)
	}
	if _, err := os.Stat(EventsPath(dest)); err != nil {
		t.Fatal(err)
	}
}

func TestBothLeavesNothingWhenOneFails(t *testing.T) {
	for name, b := range map[string]*Both{
		"events":   {DB: fileSnapshotter{make(chan string, 1)}, Events: fakeEvents{errors.New("no stream")}},
		"database": {DB: failingDB{}, Events: fakeEvents{}},
	} {
		dir := t.TempDir()
		if err := b.Snapshot(t.Context(), filepath.Join(dir, Name(t0))); err == nil {
			t.Errorf("%s failed, but Snapshot didn't", name)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Errorf("%s failed, and %v is left", name, entries)
		}
	}
}

func TestRotateTakesTheEventsAlong(t *testing.T) {
	dir := t.TempDir()
	for i := range 3 {
		n := Name(t0.Add(time.Duration(i) * Interval))
		touch(t, dir, n)
		touch(t, dir, filepath.Base(EventsPath(n)))
	}
	// A crash once left an event log's snapshot without its database's.
	touch(t, dir, filepath.Base(EventsPath(Name(t0.Add(-Interval)))))
	if err := Rotate(dir, 1, ""); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	want := []string{"fibre-recorder-20261215T030000Z.db", "fibre-recorder-20261215T030000Z.events"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestRotateTakesTheEventsOfAFutureSnapshotAlong(t *testing.T) {
	dir := t.TempDir()
	// A clock that was once ahead left a newer-looking pair.
	for _, n := range []string{Name(t0), Name(t0.Add(30 * Interval))} {
		touch(t, dir, n)
		touch(t, dir, filepath.Base(EventsPath(n)))
	}
	if err := Rotate(dir, 1, Name(t0)); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Errorf("left %v, want only the pair just written", entries)
	}
}

func TestBothReplacesALoneEventsSnapshot(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, Name(t0))
	if err := os.WriteFile(EventsPath(dest), []byte("left by a crash"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (&Both{DB: fileSnapshotter{make(chan string, 1)}, Events: fakeEvents{}}).Snapshot(t.Context(), dest); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(EventsPath(dest)); string(b) != "events" {
		t.Errorf("events snapshot %q", b)
	}
}
