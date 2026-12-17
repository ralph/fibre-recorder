package events

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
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

	turn   chan struct{} // the lock: whoever put something in has it
	unsure bool          // the last write may be in the stream in part; the lock guards it

	// Append writes a commit: Log.Append, unless a test has it fail.
	Append func(ctx context.Context, last uint64, c Commit) (uint64, error)
}

// NewWriter returns the writer of a log. Projections join with Project, and
// then Start reads the stream.
func NewWriter(l *Log) *Writer {
	return &Writer{log: l, turn: make(chan struct{}, 1), Append: l.Append}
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

// Do runs a command: decide looks at the projections, which nothing else
// changes meanwhile, and returns what happened, and Do appends it in order
// and returns once the projections have it. If decide fails, nothing is
// written. Commits without an ID get one. Once decided, they're written,
// also if the caller has gone. An error wraps ErrUnsure if some may be
// written.
func (w *Writer) Do(ctx context.Context, decide func() ([]Commit, error)) error {
	if err := w.lock(ctx); err != nil {
		return err
	}
	defer func() { <-w.turn }()
	commits, err := decide()
	if err != nil || len(commits) == 0 {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), appendTimeout)
	defer cancel()
	last := w.follower.Position()
	for _, c := range commits {
		if c.ID == "" {
			c.ID = uuid.Must(uuid.NewV7()).String()
		}
		seq, err := w.Append(ctx, last, c)
		if err != nil {
			w.unsure = true
			return fmt.Errorf("%s %s: %w (%w)", c.Events[0].Topic, c.Events[0].ID, err, ErrUnsure)
		}
		last = seq
	}
	if err := w.follower.Wait(ctx, last); err != nil {
		w.unsure = true
		return fmt.Errorf("%w (%w)", err, ErrUnsure)
	}
	return nil
}

// lock takes the writers' lock, unless ctx ends first. After a write that
// may be in the stream in part, it first waits until the projections have
// all there is.
func (w *Writer) lock(ctx context.Context) error {
	if err := ctx.Err(); err != nil { // select would pick at random between both
		return err
	}
	select {
	case w.turn <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	if !w.unsure {
		return nil
	}
	if err := w.sync(ctx); err != nil {
		<-w.turn
		return err
	}
	w.unsure = false
	return nil
}

// sync returns once the projections have every commit that is in the stream
// now.
func (w *Writer) sync(ctx context.Context) error {
	last, err := w.log.Last(ctx)
	if err != nil {
		return err
	}
	return w.follower.Wait(ctx, last)
}

// Forget purges what the stream has of one thing (Log.Forget).
func (w *Writer) Forget(ctx context.Context, topic, id string) error {
	return w.log.Forget(ctx, topic, id)
}
