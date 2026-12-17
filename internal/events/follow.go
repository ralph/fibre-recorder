package events

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/nats-io/nats.go/jetstream"
)

// ErrStopped is what a Follower that stopped without an error of its own
// returns: its context ended, or the log was closed.
var ErrStopped = errors.New("events: no longer followed")

// Follower hands every commit to a projection, in order.
type Follower struct {
	mu       sync.Mutex
	position uint64
	err      error
	changed  chan struct{} // closed and replaced whenever position or err changes

	msgs jetstream.MessagesContext
	done chan struct{} // closed when apply won't be called again
}

// Follow hands every commit, from the first on, to apply, and then each new
// one, until ctx ends, the log closes, or apply returns an error. It returns
// once apply has had everything that was in the stream when Follow was
// called. Nothing may write to the stream before it returns: start the writer
// after Follow, or it decides on a state that isn't complete yet.
//
// apply runs on one goroutine and must not block for long: writers wait for
// it (Wait).
func (l *Log) Follow(ctx context.Context, apply func(Commit) error) (*Follower, error) {
	info, err := l.stream.Info(ctx)
	if err != nil {
		return nil, fmt.Errorf("events: %w", err)
	}
	c, err := l.stream.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{DeliverPolicy: jetstream.DeliverAllPolicy})
	if err != nil {
		return nil, fmt.Errorf("events: %w", err)
	}
	msgs, err := c.Messages()
	if err != nil {
		return nil, fmt.Errorf("events: %w", err)
	}
	f := &Follower{changed: make(chan struct{}), msgs: msgs, done: make(chan struct{})}
	// A purge leaves the stream's last sequence where it was, also when the
	// last commits are gone: then nothing after them is delivered.
	start := info.State.LastSeq
	if info.State.Msgs == 0 {
		f.set(start, nil)
	}
	go func() {
		defer close(f.done)
		defer context.AfterFunc(ctx, msgs.Stop)()
		for {
			m, err := msgs.Next()
			if err != nil {
				if errors.Is(err, jetstream.ErrMsgIteratorClosed) || ctx.Err() != nil {
					err = ErrStopped
				}
				f.set(0, err)
				return
			}
			commit, pending, err := decode(m)
			if err == nil {
				err = apply(commit)
			}
			if err != nil {
				msgs.Stop()
				f.set(0, fmt.Errorf("events: commit %d: %w", commit.Seq, err))
				return
			}
			pos := commit.Seq
			if pending == 0 {
				pos = max(pos, start)
			}
			f.set(pos, nil)
		}
	}()
	if err := f.Wait(ctx, start); err != nil {
		f.stop()
		return nil, err
	}
	l.mu.Lock()
	l.followers = append(l.followers, f)
	l.mu.Unlock()
	return f, nil
}

// stop ends the follower and returns once apply won't be called again.
func (f *Follower) stop() {
	f.msgs.Stop()
	<-f.done
}

func (f *Follower) set(pos uint64, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return
	}
	f.position = max(f.position, pos)
	f.err = err
	close(f.changed)
	f.changed = make(chan struct{})
}

// Position is the sequence up to which apply has had everything: what an
// append expects when it was decided on that state.
func (f *Follower) Position() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.position
}

// Wait returns once apply has had everything up to seq, or with the reason
// it never will.
func (f *Follower) Wait(ctx context.Context, seq uint64) error {
	for {
		f.mu.Lock()
		pos, err, changed := f.position, f.err, f.changed
		f.mu.Unlock()
		switch {
		case pos >= seq:
			return nil
		case err != nil:
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}
