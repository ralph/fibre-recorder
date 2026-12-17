package events

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// appendTimeout is how long a command's commits may take to be written and
// applied.
const appendTimeout = time.Minute

// ErrUnsure is a write whose commits may be in the stream, all or some of
// them.
var ErrUnsure = errors.New("what was decided may be written")

// Writer is the stream's one writer (decision 47): one lock that every
// command takes, whatever it is about, and one follower that hands every
// commit to each projection. So each append can expect the stream's last
// sequence, and what a command decides on is all there is.
type Writer struct {
	log      *Log
	appliers []func(Commit) error
	follower *Follower

	mu     sync.Mutex
	unsure bool // the last write may be in the stream in part; mu guards it

	// Append writes a commit: Log.Append, unless a test has it fail.
	Append func(ctx context.Context, last uint64, c Commit) (uint64, error)
}

// NewWriter returns the writer of a log. Projections join with Project, and
// then Start reads the stream.
func NewWriter(l *Log) *Writer {
	return &Writer{log: l, Append: l.Append}
}

// Project has apply get every commit, old and new, in order. Only before
// Start. apply must not block for long: writers wait for it.
func (w *Writer) Project(apply func(Commit) error) {
	w.appliers = append(w.appliers, apply)
}

// Start reads the stream into the projections and returns once they have
// all of it. They keep up with it until ctx ends, which must be after the
// last write.
func (w *Writer) Start(ctx context.Context) error {
	f, err := w.log.Follow(ctx, func(c Commit) error {
		for _, apply := range w.appliers {
			if err := apply(c); err != nil {
				return err
			}
		}
		return nil
	})
	w.follower = f
	return err
}

// Sync returns once the projections have every commit that is in the stream
// now.
func (w *Writer) Sync(ctx context.Context) error {
	last, err := w.log.Last(ctx)
	if err != nil {
		return err
	}
	return w.follower.Wait(ctx, last)
}

// Lock takes the writers' lock: from now on, nothing changes the projections
// but what the holder writes. After a write that may be in the stream in
// part, it first waits until they have all there is.
func (w *Writer) Lock(ctx context.Context) error {
	w.mu.Lock()
	if !w.unsure {
		return nil
	}
	if err := w.Sync(ctx); err != nil {
		w.mu.Unlock()
		return err
	}
	w.unsure = false
	return nil
}

// Unlock lets the next writer go.
func (w *Writer) Unlock() { w.mu.Unlock() }

// Write appends commits in order, while the lock is held, and returns once
// the projections have them. Once it's called, they're written, also if the
// caller has gone. An error wraps ErrUnsure if some may be written.
func (w *Writer) Write(ctx context.Context, commits ...Commit) error {
	if len(commits) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), appendTimeout)
	defer cancel()
	last := w.follower.Position()
	for _, c := range commits {
		seq, err := w.Append(ctx, last, c)
		if err != nil {
			w.unsure = true
			return fmt.Errorf("%s %s: %w (%w)", c.topic(), c.id(), err, ErrUnsure)
		}
		last = seq
	}
	if err := w.follower.Wait(ctx, last); err != nil {
		w.unsure = true
		return fmt.Errorf("%w (%w)", err, ErrUnsure)
	}
	return nil
}

// Forget purges what the stream has of one thing (Log.Forget).
func (w *Writer) Forget(ctx context.Context, topic, id string) error {
	return w.log.Forget(ctx, topic, id)
}

func (c Commit) topic() string {
	if len(c.Events) == 0 {
		return ""
	}
	return c.Events[0].Topic
}

func (c Commit) id() string {
	if len(c.Events) == 0 {
		return ""
	}
	return c.Events[0].ID
}
