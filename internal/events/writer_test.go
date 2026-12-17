package events

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
)

// kinds keeps the kinds of the commits a projection got.
type kinds struct {
	mu  sync.Mutex
	got []string
}

func (k *kinds) apply(c Commit) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.got = append(k.got, c.Events[0].Kind)
	return nil
}

func (k *kinds) all() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.got)
}

// Every projection gets every commit, in order, before Write returns.
func TestWriterFansOut(t *testing.T) {
	l := open(t, t.TempDir())
	ctx := t.Context()
	if _, err := l.Append(ctx, 0, commit("c0", ev("recording", "r1", "booked"))); err != nil {
		t.Fatal(err)
	}
	w := NewWriter(l)
	var a, b kinds
	w.Project(a.apply)
	w.Project(b.apply)
	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := w.Lock(ctx); err != nil {
		t.Fatal(err)
	}
	err := w.Write(ctx, commit("c1", ev("person", "p1", "joined")), commit("c2", ev("device", "d1", "paired")))
	w.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"booked", "joined", "paired"}
	if !slices.Equal(a.all(), want) || !slices.Equal(b.all(), want) {
		t.Errorf("%v, %v; want %v", a.all(), b.all(), want)
	}
}

// After a write that went in only in part, the next writer first sees what
// did.
func TestWriterUnsure(t *testing.T) {
	l := open(t, t.TempDir())
	ctx := t.Context()
	w := NewWriter(l)
	var a kinds
	w.Project(a.apply)
	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}
	cut := errors.New("power cut")
	n := 0
	w.Append = func(ctx context.Context, last uint64, c Commit) (uint64, error) {
		if n++; n > 1 {
			return 0, cut
		}
		return l.Append(ctx, last, c)
	}
	if err := w.Lock(ctx); err != nil {
		t.Fatal(err)
	}
	err := w.Write(ctx, commit("c1", ev("person", "p1", "joined")), commit("c2", ev("device", "d1", "paired")))
	w.Unlock()
	if !errors.Is(err, ErrUnsure) || !errors.Is(err, cut) {
		t.Fatalf("%v, want ErrUnsure", err)
	}
	w.Append = l.Append
	if err := w.Lock(ctx); err != nil {
		t.Fatal(err)
	}
	defer w.Unlock()
	if got := a.all(); !slices.Equal(got, []string{"joined"}) {
		t.Errorf("%v, want the one that was written", got)
	}
	if err := w.Write(ctx, commit("c3", ev("device", "d1", "paired"))); err != nil {
		t.Errorf("the next write: %v", err)
	}
}
