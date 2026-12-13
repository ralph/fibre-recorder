package backup

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"fibre-recorder/internal/clock"
)

var t0 = time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC)

type fileSnapshotter struct{ made chan string }

func (f fileSnapshotter) Snapshot(_ context.Context, dest string) error {
	if err := os.WriteFile(dest, []byte("db"), 0o600); err != nil {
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
	if err := Rotate(dir, 2); err != nil {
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
