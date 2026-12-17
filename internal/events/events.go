// Package events keeps the recorder's event log: a NATS server with JetStream
// that runs inside the process, without a network listener, and one stream of
// events (decision 44, spec "event sourcing" §3, §4).
//
// A command's events about one thing (a recording, a person, ...) go into one
// message, a Commit, so they are stored all together or not at all. A commit
// is about one thing only, so that forgetting a deleted recording takes
// nothing of the others with it. Append writes a commit if the stream is still where
// its writer read it; Follow hands every commit, old and new, to a projection.
package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// Stream is the name of the stream that holds every event.
const Stream = "RECORDER"

// prefix starts every subject: fr.<topic>.<id>.<kind>.
const prefix = "fr"

// Version is the schema version of the commits this build writes.
const Version = 1

// Headers of a commit's message, besides Nats-Msg-Id (the commit's id).
const (
	headerVersion = "Fr-Version"
	headerBy      = "Fr-By"
)

// The server's limits. The stream itself has none: nothing may expire. 1 GB
// is about three million events of today's size, the memory is for the
// server's own needs (the stream is on disk).
const (
	maxStore  = 1 << 30
	maxMemory = 32 << 20
)

// startTimeout is how long the server may take to start: replaying its files
// on a slow NAS. 100,000 events took 0.2 s there (spike, 17 December 2026).
const startTimeout = time.Minute

// ErrConflict means that the stream has moved on since the writer read it.
// The writer reads again and decides anew.
var ErrConflict = errors.New("events: the stream has changed since it was read")

// Options configure Open.
type Options struct {
	// Dir is the server's folder. Nothing else may use it.
	Dir string
	// Sync is how often written events are synced to disk; 0: after every
	// write.
	Sync time.Duration
	Log  *slog.Logger
}

// Log is the event log.
type Log struct {
	srv    *server.Server
	nc     *nats.Conn
	js     jetstream.JetStream
	stream jetstream.Stream
	fatal  chan error // what the server couldn't go on with

	mu        sync.Mutex
	followers []*Follower

	// purging keeps Forget and Snapshot apart: a snapshot copies the stream
	// message by message, and a purge meanwhile could leave a recording in
	// it only in part.
	purging sync.Mutex
}

// Event is one thing that happened to one thing: a recording, a person, a
// device, a playlist.
type Event struct {
	Topic string          `json:"topic"` // "recording"
	ID    string          `json:"id"`    // its id
	Kind  string          `json:"kind"`  // "booked"
	Data  json.RawMessage `json:"data,omitempty"`
}

// Commit is what one command made happen to one thing: one message in the
// stream, named after its first event. All its events have the same topic and
// id.
type Commit struct {
	// Seq is its place in the stream. Set when it's read, and by Append.
	Seq uint64 `json:"-"`
	// ID identifies the command: letters, digits, "-" and "_", like a UUID.
	ID string `json:"-"`
	// By is who it was: a person's id, or "recorder" (letters, digits, "-"
	// and "_").
	By string `json:"-"`
	// Version is the schema version it was written with. Set when it's read.
	Version int       `json:"-"`
	At      time.Time `json:"at"`
	Events  []Event   `json:"events"`
}

// Open starts the server and makes or updates the stream.
func Open(ctx context.Context, o Options) (*Log, error) {
	srv, err := server.NewServer(serverOptions(o))
	if err != nil {
		return nil, fmt.Errorf("events: %w", err)
	}
	l := &Log{srv: srv, fatal: make(chan error, 1)}
	log := o.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	srv.SetLoggerV2(logger{log, l.fatal}, false, false, false)
	go srv.Start()
	if err := l.started(ctx); err != nil {
		l.Close()
		return nil, err
	}
	if l.nc, err = nats.Connect("", nats.InProcessServer(srv), nats.Name("fibre-recorder")); err != nil {
		l.Close()
		return nil, fmt.Errorf("events: %w", err)
	}
	if l.js, err = jetstream.New(l.nc); err == nil {
		l.stream, err = l.js.CreateOrUpdateStream(ctx, streamConfig())
	}
	if err != nil {
		l.Close()
		return nil, fmt.Errorf("events: %w", err)
	}
	return l, nil
}

// started waits until the server takes connections, or says why it can't: a
// folder it can't write gives up at once, not after startTimeout.
func (l *Log) started(ctx context.Context) error {
	deadline := time.Now().Add(startTimeout)
	for !l.srv.ReadyForConnections(100 * time.Millisecond) {
		select {
		case err := <-l.fatal:
			return fmt.Errorf("events: %w", err)
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if time.Now().After(deadline) {
			return errors.New("events: the server didn't start")
		}
	}
	return nil
}

func serverOptions(o Options) *server.Options {
	return &server.Options{
		ServerName: "fibre-recorder",
		DontListen: true, // nothing outside the process reaches it
		NoSigs:     true, // the recorder has its own
		JetStream:  true,
		StoreDir:   o.Dir,
		// JetStream's own default is to sync every 2 minutes.
		SyncAlways:         o.Sync == 0,
		SyncInterval:       o.Sync,
		JetStreamMaxStore:  maxStore,
		JetStreamMaxMemory: maxMemory,
	}
}

func streamConfig() jetstream.StreamConfig {
	return jetstream.StreamConfig{
		Name:     Stream,
		Subjects: []string{prefix + ".>"},
		Storage:  jetstream.FileStorage,
		// No limits: nothing expires. A full store refuses writes instead
		// of dropping the oldest events.
		Retention:         jetstream.LimitsPolicy,
		Discard:           jetstream.DiscardNew,
		MaxMsgsPerSubject: -1,
		// No single event is deleted; a deleted recording's whole subject
		// is purged (Forget), so purges stay allowed.
		DenyDelete: true,
	}
}

// Close stops the followers, waits until their projections have stopped, and
// stops the server. With an interval for syncing, what was written since the
// last sync is left to the system's cache.
func (l *Log) Close() {
	l.mu.Lock()
	followers := l.followers
	l.followers = nil
	l.mu.Unlock()
	for _, f := range followers {
		f.stop()
	}
	if l.nc != nil {
		l.nc.Close()
	}
	l.srv.Shutdown()
	l.srv.WaitForShutdown()
}

// Ping reports whether the log takes events. It asks the server nothing, so
// that a health check every few seconds costs nothing.
func (l *Log) Ping(context.Context) error {
	if !l.srv.Running() || !l.srv.JetStreamEnabled() || !l.nc.IsConnected() {
		return errors.New("events: the server isn't running")
	}
	return nil
}

// Last returns the stream's last sequence: what an append expects that
// hasn't read the stream.
func (l *Log) Last(ctx context.Context) (uint64, error) {
	info, err := l.stream.Info(ctx)
	if err != nil {
		return 0, fmt.Errorf("events: %w", err)
	}
	return info.State.LastSeq, nil
}

// Append writes c if the stream's last sequence is still last, and returns
// the commit's sequence. Otherwise it returns ErrConflict and writes nothing;
// also when c itself was written meanwhile, so a writer that tries again
// decides anew on what is there. A commit with the ID of one written in the
// last two minutes is never stored twice: Append returns that one's sequence.
func (l *Log) Append(ctx context.Context, last uint64, c Commit) (uint64, error) {
	if err := c.check(); err != nil {
		return 0, err
	}
	data, err := json.Marshal(c)
	if err != nil {
		return 0, err
	}
	first := c.Events[0]
	m := nats.NewMsg(subject(first.Topic, first.ID, first.Kind))
	m.Data = data
	m.Header.Set(headerVersion, strconv.Itoa(Version))
	m.Header.Set(headerBy, c.By)
	ack, err := l.js.PublishMsg(ctx, m, jetstream.WithMsgID(c.ID), jetstream.WithExpectLastSequence(last))
	if apiErr := (*jetstream.APIError)(nil); errors.As(err, &apiErr) &&
		(apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence || apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequenceConstant) {
		return 0, ErrConflict
	}
	if err != nil {
		return 0, fmt.Errorf("events: %w", err)
	}
	return ack.Sequence, nil
}

func (c Commit) check() error {
	switch {
	case c.ID == "":
		return errors.New("events: a commit needs an id")
	case c.By == "":
		return errors.New("events: a commit needs somebody who did it")
	case c.At.IsZero():
		return errors.New("events: a commit needs a time")
	case len(c.Events) == 0:
		return errors.New("events: a commit needs events")
	case !token(c.ID) || !token(c.By):
		// NATS trims header values: " a" would be "a".
		return fmt.Errorf("events: %q by %q: only letters, digits, - and _", c.ID, c.By)
	}
	for _, e := range c.Events {
		if e.Topic != c.Events[0].Topic || e.ID != c.Events[0].ID {
			return fmt.Errorf("events: a commit is about one thing, not %s %s and %s %s", c.Events[0].Topic, c.Events[0].ID, e.Topic, e.ID)
		}
		for _, t := range []string{e.Topic, e.ID, e.Kind} {
			if !token(t) {
				return fmt.Errorf("events: %q can't be part of a subject", t)
			}
		}
		if len(e.Data) > 0 && !json.Valid(e.Data) {
			return fmt.Errorf("events: the data of %s %s isn't JSON", e.Topic, e.Kind)
		}
	}
	return nil
}

// token reports whether s can be one part of a subject: letters, digits, "-"
// and "_".
func token(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func subject(topic, id, kind string) string {
	return strings.Join([]string{prefix, topic, id, kind}, ".")
}

// Forget purges every commit about topic and id: what a deleted recording
// leaves. Every follower has had everything first, so none misses a commit
// that is purged before it got there.
func (l *Log) Forget(ctx context.Context, topic, id string) error {
	if !token(topic) || !token(id) {
		return fmt.Errorf("events: %q %q can't be part of a subject", topic, id)
	}
	info, err := l.stream.Info(ctx)
	if err != nil {
		return fmt.Errorf("events: %w", err)
	}
	l.mu.Lock()
	followers := l.followers
	l.mu.Unlock()
	for _, f := range followers {
		if err := f.Wait(ctx, info.State.LastSeq); err != nil && !errors.Is(err, ErrStopped) {
			return err
		}
	}
	l.purging.Lock()
	defer l.purging.Unlock()
	return l.stream.Purge(ctx, jetstream.WithPurgeSubject(subject(topic, id, ">")))
}

// decode reads a message of the stream, with how many come after it.
func decode(m jetstream.Msg) (c Commit, pending uint64, err error) {
	meta, err := m.Metadata()
	if err != nil {
		return c, 0, err
	}
	c.Seq = meta.Sequence.Stream
	h := m.Headers()
	// The version first: a newer one may not even parse.
	if c.Version, err = strconv.Atoi(h.Get(headerVersion)); err != nil {
		return c, 0, fmt.Errorf("events: commit %d has no version", c.Seq)
	}
	if c.Version > Version {
		return c, 0, fmt.Errorf("events: commit %d was written by a newer version (%d)", c.Seq, c.Version)
	}
	if err := json.Unmarshal(m.Data(), &c); err != nil {
		return c, 0, fmt.Errorf("events: commit %d: %w", c.Seq, err)
	}
	c.ID = h.Get(nats.MsgIdHdr)
	c.By = h.Get(headerBy)
	return c, meta.NumPending, nil
}

// logger hands the server's log to the recorder's: notices are debug, so a
// normal start says nothing. A fatal error goes to fatal as well: the server
// stops starting after it.
type logger struct {
	log   *slog.Logger
	fatal chan<- error
}

func (g logger) Noticef(f string, v ...any) {
	if g.log.Enabled(context.Background(), slog.LevelDebug) {
		g.log.Debug("events: " + fmt.Sprintf(f, v...))
	}
}
func (g logger) Warnf(f string, v ...any) { g.log.Warn("events: " + fmt.Sprintf(f, v...)) }
func (g logger) Fatalf(f string, v ...any) {
	msg := fmt.Sprintf(f, v...)
	g.log.Error("events: " + msg)
	select {
	case g.fatal <- errors.New(msg):
	default:
	}
}
func (g logger) Errorf(f string, v ...any) { g.log.Error("events: " + fmt.Sprintf(f, v...)) }
func (g logger) Debugf(f string, v ...any) { g.Noticef(f, v...) }
func (g logger) Tracef(string, ...any)     {}
