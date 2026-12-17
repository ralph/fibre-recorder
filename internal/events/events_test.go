package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

var at = time.Date(2026, 12, 17, 20, 15, 0, 0, time.UTC)

func open(t *testing.T, dir string) *Log {
	t.Helper()
	l, err := Open(t.Context(), Options{Dir: dir, Sync: 2 * time.Minute, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	return l
}

func commit(id string, events ...Event) Commit {
	return Commit{ID: id, By: "recorder", At: at, Events: events}
}

func ev(topic, id, kind string) Event {
	return Event{Topic: topic, ID: id, Kind: kind, Data: json.RawMessage(`{"title":"Programme"}`)}
}

// projection keeps what Follow hands it.
type projection struct {
	mu      sync.Mutex
	commits []Commit
}

func (p *projection) apply(c Commit) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.commits = append(p.commits, c)
	return nil
}

func (p *projection) seqs() []uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []uint64
	for _, c := range p.commits {
		out = append(out, c.Seq)
	}
	return out
}

func TestAppendAndFollow(t *testing.T) {
	ctx := t.Context()
	l := open(t, t.TempDir())
	var p projection
	f, err := l.Follow(ctx, p.apply)
	if err != nil {
		t.Fatal(err)
	}
	if f.Position() != 0 {
		t.Fatalf("an empty stream: position %d", f.Position())
	}
	// A booking that has to wait: two events, one commit.
	c := commit("cmd-1", ev("recording", "r1", "booked"), ev("recording", "r1", "blocked"))
	seq, err := l.Append(ctx, f.Position(), c)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Wait(ctx, seq); err != nil {
		t.Fatal(err)
	}
	got := p.commits[0]
	if got.Seq != seq || got.ID != "cmd-1" || got.By != "recorder" || got.Version != Version || !got.At.Equal(at) {
		t.Errorf("read back %+v", got)
	}
	if len(got.Events) != 2 || got.Events[1].ID != "r1" || got.Events[1].Kind != "blocked" || string(got.Events[0].Data) != `{"title":"Programme"}` {
		t.Errorf("events read back: %+v", got.Events)
	}
	msg, err := l.stream.GetMsg(ctx, seq)
	if err != nil {
		t.Fatal(err)
	}
	if msg.Subject != "fr.recording.r1.booked" {
		t.Errorf("subject %q: named after the first event", msg.Subject)
	}
}

func TestAppendExpectsTheLastSequence(t *testing.T) {
	ctx := t.Context()
	l := open(t, t.TempDir())
	first, err := l.Append(ctx, 0, commit("a", ev("recording", "r1", "booked")))
	if err != nil {
		t.Fatal(err)
	}
	// Somebody decided on the empty stream, too late.
	if _, err := l.Append(ctx, 0, commit("b", ev("recording", "r2", "booked"))); !errors.Is(err, ErrConflict) {
		t.Fatalf("a stale writer: %v, want ErrConflict", err)
	}
	if got := lastSeq(t, l); got != first {
		t.Fatalf("last %d after a refused append, want %d", got, first)
	}
	if _, err := l.Append(ctx, first, commit("b", ev("recording", "r2", "booked"))); err != nil {
		t.Fatal(err)
	}
}

func TestTheSameCommitTwiceIsStoredOnce(t *testing.T) {
	ctx := t.Context()
	l := open(t, t.TempDir())
	c := commit("cmd-1", ev("recording", "r1", "booked"))
	first, err := l.Append(ctx, 0, c)
	if err != nil {
		t.Fatal(err)
	}
	// The answer was lost on the way, and the writer tries again: the
	// stream has moved on, so it reads and decides anew.
	if _, err := l.Append(ctx, 0, c); !errors.Is(err, ErrConflict) {
		t.Fatalf("again on the old state: %v, want ErrConflict", err)
	}
	// Even expecting the new state, the same commit isn't stored twice.
	again, err := l.Append(ctx, first, c)
	if err != nil || again != first {
		t.Fatalf("again on the new state: %d, %v; want %d", again, err, first)
	}
	if got := lastSeq(t, l); got != first {
		t.Errorf("stored twice: last %d", got)
	}
}

func TestAppendRefusesWhatCantBeStored(t *testing.T) {
	l := open(t, t.TempDir())
	ok := ev("recording", "r1", "booked")
	for name, c := range map[string]Commit{
		"no id":       {By: "x", At: at, Events: []Event{ok}},
		"nobody":      {ID: "a", At: at, Events: []Event{ok}},
		"no time":     {ID: "a", By: "x", Events: []Event{ok}},
		"no events":   commit("a"),
		"dot in id":   commit("a", ev("recording", "r.1", "booked")),
		"wildcard":    commit("a", ev("recording", "*", "booked")),
		"rest":        commit("a", ok, ev("recording", "r2", ">")),
		"space":       commit("a", ev("recording", "r 1", "booked")),
		"empty topic": commit("a", ev("", "r1", "booked")),
		"not json":    commit("a", Event{Topic: "recording", ID: "r1", Kind: "booked", Data: json.RawMessage("{")}),
		"two things":  commit("a", ok, ev("recording", "r2", "planned")),
		"two topics":  commit("a", ok, ev("person", "r1", "named")),
		"spaced id":   {ID: " a", By: "x", At: at, Events: []Event{ok}},
		"odd person":  {ID: "a", By: "Ada Lovelace", At: at, Events: []Event{ok}},
	} {
		if _, err := l.Append(t.Context(), 0, c); err == nil || errors.Is(err, ErrConflict) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestEventsOutliveARestart(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	l := open(t, dir)
	var last uint64
	for i := range 3 {
		var err error
		if last, err = l.Append(ctx, last, commit(fmt.Sprint(i), ev("recording", fmt.Sprintf("r%d", i), "booked"))); err != nil {
			t.Fatal(err)
		}
	}
	l.Close()

	l = open(t, dir)
	var p projection
	f, err := l.Follow(ctx, p.apply)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.seqs(); len(got) != 3 || f.Position() != last {
		t.Fatalf("after a restart: %v, position %d; want 3 up to %d", got, f.Position(), last)
	}
}

func TestForgetPurgesOneRecording(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	l := open(t, dir)
	var last uint64
	for _, c := range []Commit{
		commit("1", ev("recording", "r1", "booked")),
		commit("2", ev("recording", "r2", "booked")),
		commit("3", ev("recording", "r1", "cancelled")),
	} {
		var err error
		if last, err = l.Append(ctx, last, c); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Forget(ctx, "recording", "r1"); err != nil {
		t.Fatal(err)
	}
	if err := l.Forget(ctx, "recording", "r*"); err == nil {
		t.Error("a wildcard was forgotten")
	}
	// The last commit is gone, its sequence isn't: the next append still
	// expects it.
	if got := lastSeq(t, l); got != last {
		t.Fatalf("last %d after the purge, want %d", got, last)
	}
	l.Close()

	l = open(t, dir)
	var p projection
	f, err := l.Follow(ctx, p.apply)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.seqs(); len(got) != 1 || got[0] != 2 {
		t.Fatalf("left: %v, want only r2's commit", got)
	}
	if f.Position() != last {
		t.Fatalf("position %d, want %d: the purged commits were the last", f.Position(), last)
	}
	if _, err := l.Append(ctx, f.Position(), commit("4", ev("recording", "r3", "booked"))); err != nil {
		t.Fatalf("appending after the purge: %v", err)
	}
}

func TestFollowAfterEverythingWasForgotten(t *testing.T) {
	ctx := t.Context()
	l := open(t, t.TempDir())
	last, err := l.Append(ctx, 0, commit("1", ev("recording", "r1", "booked")))
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Forget(ctx, "recording", "r1"); err != nil {
		t.Fatal(err)
	}
	f, err := l.Follow(ctx, (&projection{}).apply)
	if err != nil || f.Position() != last {
		t.Fatalf("position %d, %v; want %d", f.Position(), err, last)
	}
}

func TestAFailedProjectionStops(t *testing.T) {
	ctx := t.Context()
	l := open(t, t.TempDir())
	broken := errors.New("unknown kind")
	f, err := l.Follow(ctx, func(c Commit) error {
		if c.Events[0].Kind == "odd" {
			return broken
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	seq, err := l.Append(ctx, 0, commit("1", ev("recording", "r1", "odd")))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Wait(ctx, seq); !errors.Is(err, broken) || !strings.Contains(err.Error(), "commit 1") {
		t.Fatalf("wait: %v, want the projection's error", err)
	}
}

func TestAFailedProjectionFailsFollow(t *testing.T) {
	ctx := t.Context()
	l := open(t, t.TempDir())
	if _, err := l.Append(ctx, 0, commit("1", ev("recording", "r1", "booked"))); err != nil {
		t.Fatal(err)
	}
	broken := errors.New("broken")
	if _, err := l.Follow(ctx, func(Commit) error { return broken }); !errors.Is(err, broken) {
		t.Fatalf("follow: %v", err)
	}
}

func TestFollowingEnds(t *testing.T) {
	l := open(t, t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	f, err := l.Follow(ctx, (&projection{}).apply)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := f.Wait(t.Context(), 1); !errors.Is(err, ErrStopped) {
		t.Fatalf("after the context: %v", err)
	}

	f, err = l.Follow(t.Context(), (&projection{}).apply)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	if err := f.Wait(t.Context(), 1); !errors.Is(err, ErrStopped) {
		t.Fatalf("after Close: %v", err)
	}
}

func TestOnlyKnownVersionsAreRead(t *testing.T) {
	for version, want := range map[string]string{"": "no version", "2": "newer version"} {
		ctx := t.Context()
		l := open(t, t.TempDir())
		m := nats.NewMsg("fr.recording.r1.booked")
		m.Data = []byte(`{"at":"2026-12-17T20:15:00Z","events":"a newer shape"}`)
		if version != "" {
			m.Header.Set(headerVersion, version)
		}
		if _, err := l.js.PublishMsg(ctx, m); err != nil {
			t.Fatal(err)
		}
		var p projection
		if _, err := l.Follow(ctx, p.apply); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("version %q: %v, want %q", version, err, want)
		}
		if len(p.seqs()) != 0 {
			t.Errorf("version %q reached the projection", version)
		}
	}
}

func TestForgetWaitsForTheFollowers(t *testing.T) {
	ctx := t.Context()
	l := open(t, t.TempDir())
	release := make(chan struct{})
	var p projection
	if _, err := l.Follow(ctx, func(c Commit) error {
		<-release
		return p.apply(c)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Append(ctx, 0, commit("1", ev("recording", "r1", "booked"))); err != nil {
		t.Fatal(err)
	}
	// The recording is deleted before the projection has seen it.
	forgot := make(chan error, 1)
	go func() { forgot <- l.Forget(ctx, "recording", "r1") }()
	select {
	case err := <-forgot:
		t.Fatalf("Forget didn't wait for the follower: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-forgot; err != nil {
		t.Fatal(err)
	}
	if got := p.seqs(); len(got) != 1 {
		t.Fatalf("the projection has %v, want the forgotten commit too", got)
	}
}

func TestCloseWaitsForTheProjections(t *testing.T) {
	ctx := t.Context()
	l := open(t, t.TempDir())
	release, applying := make(chan struct{}), make(chan struct{})
	if _, err := l.Follow(ctx, func(Commit) error {
		close(applying)
		<-release
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Append(ctx, 0, commit("1", ev("recording", "r1", "booked"))); err != nil {
		t.Fatal(err)
	}
	<-applying
	closed := make(chan struct{})
	go func() { l.Close(); close(closed) }()
	select {
	case <-closed:
		t.Fatal("Close returned while a projection was still at work")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-closed
}

func TestAFolderItCantWriteFailsAtOnce(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := Open(t.Context(), Options{Dir: filepath.Join(dir, "events")})
	if err == nil {
		t.Fatal("it opened")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("it took %v to say %v", d, err)
	}
}

func TestServerOptions(t *testing.T) {
	o := serverOptions(Options{Dir: "/data/events"})
	if !o.SyncAlways || !o.DontListen || !o.NoSigs || !o.JetStream || o.StoreDir != "/data/events" {
		t.Errorf("sync always: %+v", o)
	}
	o = serverOptions(Options{Sync: 2 * time.Minute})
	if o.SyncAlways || o.SyncInterval != 2*time.Minute {
		t.Errorf("sync every 2 minutes: always %v, interval %v", o.SyncAlways, o.SyncInterval)
	}
}

func TestPing(t *testing.T) {
	l := open(t, t.TempDir())
	if err := l.Ping(t.Context()); err != nil {
		t.Fatal(err)
	}
	l.Close()
	if err := l.Ping(t.Context()); err == nil {
		t.Fatal("it answers after Close")
	}
}

// lastSeq is the stream's last sequence.
func lastSeq(t *testing.T, l *Log) uint64 {
	t.Helper()
	info, err := l.stream.Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return info.State.LastSeq
}
