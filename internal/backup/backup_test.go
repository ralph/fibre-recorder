package backup

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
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
	if d := NextDue(time.Time{}, false, t0); d != 0 {
		t.Errorf("no snapshot yet: %v, want 0", d)
	}
	if d := NextDue(t0, true, t0.Add(20*time.Hour)); d != 4*time.Hour {
		t.Errorf("got %v, want 4h", d)
	}
	if d := NextDue(t0, true, t0.Add(30*time.Hour)); d != 0 {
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
		Run(ctx, clk, snap, dir, 7, slog.New(slog.NewTextHandler(io.Discard, nil)))
		close(done)
	}()

	if got := <-snap.made; got != Name(t0) {
		t.Fatalf("first snapshot %q, want %q", got, Name(t0))
	}
	waitForWaiter(t, clk)
	clk.Advance(Interval - time.Second)
	select {
	case got := <-snap.made:
		t.Fatalf("snapshot %q before a day passed", got)
	case <-time.After(50 * time.Millisecond):
	}
	clk.Advance(time.Second)
	if got := <-snap.made; got != Name(t0.Add(Interval)) {
		t.Fatalf("second snapshot %q", got)
	}
	cancel()
	<-done
}

func TestRunOffWhenKeepIsZero(t *testing.T) {
	snap := fileSnapshotter{made: make(chan string, 1)}
	Run(context.Background(), clock.NewFake(t0), snap, t.TempDir(), 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if len(snap.made) != 0 {
		t.Error("snapshot taken with keep = 0")
	}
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
