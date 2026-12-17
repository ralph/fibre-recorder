package events

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func (p *projection) kinds() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, c := range p.commits {
		out = append(out, c.Events[0].Kind)
	}
	return out
}

func write(commits ...Commit) func() ([]Commit, error) {
	return func() ([]Commit, error) { return commits, nil }
}

// Every projection gets every commit, in order, before Do returns. Commits
// without an ID get one.
func TestWriterFansOut(t *testing.T) {
	l := open(t, t.TempDir())
	ctx := t.Context()
	if _, err := l.Append(ctx, 0, commit("c0", ev("recording", "r1", "booked"))); err != nil {
		t.Fatal(err)
	}
	w := NewWriter(l)
	var a, b projection
	w.Project(a.apply)
	w.Project(b.apply)
	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := w.Do(ctx, write(commit("c1", ev("person", "p1", "joined")), commit("", ev("device", "d1", "paired")))); err != nil {
		t.Fatal(err)
	}
	want := []string{"booked", "joined", "paired"}
	if !slices.Equal(a.kinds(), want) || !slices.Equal(b.kinds(), want) {
		t.Errorf("%v, %v; want %v", a.kinds(), b.kinds(), want)
	}
	if err := w.Do(ctx, func() ([]Commit, error) { return nil, errors.New("no") }); err == nil || len(a.kinds()) != 3 {
		t.Errorf("a failed decision: %v, %v", err, a.kinds())
	}
}

// After a write that went in only in part, the next command first sees what
// did.
func TestWriterUnsure(t *testing.T) {
	l := open(t, t.TempDir())
	ctx := t.Context()
	w := NewWriter(l)
	var a projection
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
	err := w.Do(ctx, write(commit("c1", ev("person", "p1", "joined")), commit("c2", ev("device", "d1", "paired"))))
	if !errors.Is(err, ErrUnsure) || !errors.Is(err, cut) {
		t.Fatalf("%v, want ErrUnsure", err)
	}
	w.Append = l.Append
	err = w.Do(ctx, func() ([]Commit, error) {
		if got := a.kinds(); !slices.Equal(got, []string{"joined"}) {
			t.Errorf("%v, want the one that was written", got)
		}
		return []Commit{commit("c3", ev("device", "d1", "paired"))}, nil
	})
	if err != nil {
		t.Errorf("the next write: %v", err)
	}
}

// Waiting for the lock ends with the caller.
func TestWriterLockEndsWithContext(t *testing.T) {
	w := NewWriter(open(t, t.TempDir()))
	if err := w.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	held, release := make(chan struct{}), make(chan struct{})
	go w.Do(t.Context(), func() ([]Commit, error) { close(held); <-release; return nil, nil })
	<-held
	defer close(release)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := w.Do(ctx, write()); !errors.Is(err, context.Canceled) {
		t.Errorf("%v, want context.Canceled", err)
	}
}
