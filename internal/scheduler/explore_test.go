package scheduler

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ralph/fibre-recorder/internal/auth"
	"github.com/ralph/fibre-recorder/internal/config"
	"github.com/ralph/fibre-recorder/internal/finalize"
	"github.com/ralph/fibre-recorder/internal/playback"
	"github.com/ralph/fibre-recorder/internal/recorder"
)

// These tests look for what nobody thought of: they go through all sequences
// of what can happen to a recording, up to a length, and check after each
// step that what the server says is true, and in the end that nothing is
// lost, left over or stuck.

// explorer is the variable with the length of the sequences. CI takes 3, and
// 4 is good before a larger change; that takes some minutes.
const explorer = "FIBRE_EXPLORE"

func sequences(t *testing.T, ops []string, run func(b *bench, path []string)) {
	length := 2
	if s := os.Getenv(explorer); s != "" {
		var err error
		if length, err = strconv.Atoi(s); err != nil {
			t.Fatal(err)
		}
	}
	paths := [][]string{{}}
	for range length {
		var longer [][]string
		for _, p := range paths {
			for _, op := range ops {
				longer = append(longer, append(slices.Clone(p), op))
			}
		}
		paths = longer
	}
	for _, p := range paths {
		t.Run(strings.Join(p, " "), func(t *testing.T) { onBench(t, func(b *bench) { run(b, p) }) })
	}
}

// walk is one recording on its way through a sequence.
type walk struct {
	*bench
	r       *Recording
	stopped bool // before its time was over
	deleted bool
	stuck   bool // its folder can't be deleted
	crashed bool
}

func (w *walk) look() *Recording {
	w.Helper()
	got, events, err := w.s.Get(w.Context(), auth.Admin, w.r.ID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		w.Fatal(err)
	}
	ends := 0
	for _, e := range events {
		if e.Kind == EventFinished || e.Kind == EventFailed || e.Kind == EventCancelled {
			ends++
		}
	}
	over := got.State == StatePending || got.State == StateTidying || got.State == StateDone
	switch {
	case over && (got.Outcome == "" || got.FinishedAt.IsZero() || ends != 1):
		w.Errorf("%s with the outcome %q, finished at %v, %d events about it", got.State, got.Outcome, got.FinishedAt, ends)
	case !over && got.State != StateDeleting && ends != 0:
		w.Errorf("%s, but it has an event about its end", got.State)
	case got.State == StateRecording && !time.Now().Before(got.EffectiveEnd):
		w.Error("it's recording after its time")
	case (got.State == StateTidying || got.State == StateDone && got.PlaybackAvailable()) != (got.Files() == FilesReady):
		w.Errorf("%s, and the files are %q", got.State, got.Files())
	}
	return got
}

// agree checks that what could be done is what the recording said. With
// none, nothing could.
func (b *bench) agree(before *Recording, a Action, err error) {
	b.Helper()
	if before == nil {
		before = &Recording{State: "gone"}
	}
	if errors.Is(err, errPowerCut) {
		return
	}
	if listed := slices.Contains(before.Actions(), a); listed != (err == nil) {
		b.Errorf("%s while %s, with the actions %v: %v", a, before.State, before.Actions(), err)
	}
}

func (w *walk) do(op string) {
	w.Helper()
	before := w.look()
	switch op {
	case "restart":
		w.stop()
		w.start()
	case "crash":
		w.bench.crash()
		w.crashed = true
	case "sec":
		time.Sleep(time.Second)
	case "end":
		if before != nil && before.EffectiveEnd.After(time.Now()) {
			time.Sleep(time.Until(before.EffectiveEnd))
		} else {
			time.Sleep(time.Minute)
		}
	case "full": // the disk, or not any more
		w.finalizer(func(f *fakeFinalizer) {
			if f.pending == nil {
				f.pending, f.waits = finalize.ErrNoSpace, 10*time.Minute
			} else {
				f.pending = nil
			}
		})
	case "stuck":
		w.setStuck(w.r, !w.stuck)
	}
	if before == nil {
		synctest.Wait()
		return
	}
	switch op {
	case "stop":
		got, err := w.s.Cancel(w.Context(), auth.Admin, w.r.ID)
		if before.Status() != StatusFinalizing && before.StoppedAt.IsZero() { // else it changes nothing
			w.agree(before, ActionCancel, err)
		} else if err != nil && before.State != StateDeleting {
			w.Errorf("stopping it again: %v", err)
		}
		w.stopped = w.stopped || err == nil && !got.StoppedAt.IsZero()
	case "extend":
		end := before.End.Add(5 * time.Minute)
		_, err := w.s.Update(w.Context(), auth.Admin, w.r.ID, Change{End: &end})
		if conflict := new(ConflictError); !errors.As(err, &conflict) {
			w.agree(before, ActionExtend, err)
		}
	case "delete":
		left, err := w.s.Delete(w.Context(), auth.Admin, w.r.ID)
		if before.State != StateDeleting {
			w.agree(before, ActionDelete, err)
		}
		w.deleted = w.deleted || err == nil
		if err == nil && (left != nil) != w.stuck && !w.isDark() {
			w.Errorf("deleted, left: %v", left != nil)
		}
	case "play":
		_, err := w.viewers.Create(playback.Recording{ID: before.ID, Dir: before.Dir}, "")
		if before.State != StateDeleting { // then the API doesn't ask
			w.agree(before, ActionPlay, err)
		}
	}
	synctest.Wait()
}

func (w *walk) setStuck(r *Recording, stuck bool) {
	w.stuck = stuck
	mode := os.FileMode(0o755)
	if stuck {
		mode = 0o555
	}
	if err := os.Chmod(filepath.Dir(w.s.folder(r)), mode); err != nil {
		w.Fatal(err)
	}
}

// rest lets everything come to its end, and checks what that is.
func (w *walk) rest() {
	w.Helper()
	w.setDark(false)
	w.setStuck(w.r, false)
	time.Sleep(30 * time.Minute)
	w.stop()
	time.Sleep(25 * time.Hour) // whoever watched is gone
	w.start()
	time.Sleep(15 * time.Minute)
	synctest.Wait()
	w.s.mu.Lock()
	if n := len(w.s.jobs); n > 0 {
		w.Errorf("%d jobs are left", n)
	}
	w.s.mu.Unlock()
	got := w.look()
	if w.deleted != (got == nil) {
		w.Fatalf("deleted: %v, but it's %+v", w.deleted, got)
	}
	if got == nil {
		if _, err := os.Stat(w.s.folder(w.r)); !errors.Is(err, os.ErrNotExist) {
			w.Errorf("its files are left: %v", err)
		}
		return
	}
	want := StatusCompleted
	if w.stopped {
		want = StatusPartial
	}
	if got.State != StateDone || got.Status() != want {
		w.Errorf("%s, %s %v, want %s", got.State, got.Status(), got.Reasons, want)
	}
	if !w.stopped && got.FinishedAt.Before(got.EffectiveEnd) {
		w.Errorf("it was over at %v, before its end at %v", got.FinishedAt, got.EffectiveEnd)
	}
	if f := w.files(got); f != "index.m3u8 recording.json recording.mp4 thumbnail.jpg" {
		w.Errorf("files: %s", f)
	}
}

// walk books a recording that has been running for a minute.
func (b *bench) walk() *walk {
	b.lag = 10 * time.Second
	b.finalizer(func(f *fakeFinalizer) { f.takes = 5 * time.Second })
	r := b.create(Request{ChannelID: b.channels["One"], Now: true, Duration: 10 * time.Minute})
	time.Sleep(time.Minute)
	synctest.Wait()
	return &walk{bench: b, r: b.must(r)}
}

func needsPermissions(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete everything")
	}
}

func TestExplore(t *testing.T) {
	needsPermissions(t)
	sequences(t, []string{"stop", "extend", "delete", "restart", "crash", "sec", "end", "play", "full", "stuck"}, func(b *bench, path []string) {
		w := b.walk()
		for _, op := range path {
			w.do(op)
		}
		w.rest()
	})
}

// With room for one, what happens to a recording is no harm to the next.
func TestExploreNext(t *testing.T) {
	sequences(t, []string{"stop", "extend", "delete", "crash", "sec", "end"}, func(b *bench, path []string) {
		b.set(func(c *config.Recording) { c.MaxConcurrent = 1 })
		w := b.walk()
		next := b.create(Request{ChannelID: b.channels["Two"], Start: b.at("00:11"), End: b.at("00:20")})
		for _, op := range path {
			w.do(op)
		}
		w.rest()
		got, events := b.get(next)
		if w.crashed && got.Status() == StatusPartial && got.Reasons[0] == recorder.LateStart {
			return // it was dark when it was to start
		}
		if got.State != StateDone || got.Status() != StatusCompleted {
			b.Errorf("the next one is %s %v: %s", got.Status(), got.Reasons, events)
		}
		for i, c := range b.started() {
			for _, d := range b.started()[:i] {
				if c.job.Source != nil && d.job.Source != nil && c.began.Before(d.ended) {
					b.Errorf("two connections at once: %s began at %v, %s ended at %v", c.job.Dir, c.began, d.job.Dir, d.ended)
				}
			}
		}
	})
}

// Two people with separate recordings: whatever they do, each has what they
// have booked until they delete it themselves, and nothing is left then.
func TestExplorePeople(t *testing.T) {
	ops := []string{"crash", "end"}
	for _, who := range []string{"ada", "ben"} {
		ops = append(ops, who+" books", who+" stops", who+" deletes")
	}
	sequences(t, ops, func(b *bench, path []string) {
		people := []string{b.person("ada"), b.person("ben")}
		b.guide("one 00:00 00:15 Film")
		b.set(func(c *config.Recording) { c.Separate, c.MaxConcurrent = true, 9 })
		b.goTo("00:01")
		wants := map[string]map[string]bool{} // by recording
		last := map[string]string{}
		do := func(op string) {
			who, what, _ := strings.Cut(op, " ")
			r := &Recording{ID: last[who]}
			before := b.sees(who, r)
			switch {
			case op == "crash":
				b.crash()
			case op == "end":
				time.Sleep(26 * time.Minute)
			case what == "books":
				r, created := b.books(who, Request{ChannelID: b.channels["One"], Now: true})
				if created != (wants[r.ID] == nil) {
					b.Errorf("created: %v, wanted by %v", created, wants[r.ID])
				}
				if created {
					wants[r.ID] = map[string]bool{}
				}
				wants[r.ID][who], last[who] = true, r.ID
			case what == "stops":
				if before == nil || before.claims() {
					_, err := b.s.Cancel(b.Context(), who, r.ID)
					b.agree(before, ActionCancel, err)
				}
			case what == "deletes":
				_, err := b.s.Delete(b.Context(), who, r.ID)
				b.agree(before, ActionDelete, err)
				if err == nil {
					delete(wants[r.ID], who)
				}
			}
			synctest.Wait()
			for id, by := range wants {
				for _, who := range people {
					if got := b.sees(who, &Recording{ID: id}); (got != nil) != by[who] || got != nil && names(got) != who {
						b.Errorf("after %s, %s sees %+v", op, who, got)
					}
				}
			}
		}
		do("ada books")
		for _, op := range path {
			do(op)
		}
		time.Sleep(90 * time.Minute) // without a guide, it's an hour
		synctest.Wait()
		for id, by := range wants {
			got := b.sees(auth.Admin, &Recording{ID: id})
			if (got != nil) != (len(by) > 0) || got != nil && (got.State != StateDone || !got.PlaybackAvailable() || len(got.People) != len(by)) {
				b.Errorf("wanted by %v: %+v", by, got)
			}
		}
	})
}

// The power can go at any moment: each time the database is written, that's
// the first time it isn't.
func TestPowerCut(t *testing.T) {
	needsPermissions(t)
	for _, path := range []string{"end sec", "stop end", "extend end end", "full end end end", "end end play delete", "stop delete", "end delete", "full end end delete", "end end stuck delete end stuck"} {
		t.Run(path, func(t *testing.T) {
			onBench(t, func(b *bench) {
				for cut := 1; ; cut++ {
					w := b.walk()
					b.mu.Lock()
					b.commits = cut
					b.mu.Unlock()
					happened := false
					for _, op := range append(strings.Fields(path), "end", "end") {
						w.do(op)
						if b.isDark() {
							happened = true
							b.crash()
						}
					}
					w.rest()
					b.finalizer(func(f *fakeFinalizer) { f.pending = nil })
					if b.Failed() {
						b.Fatalf("after the power cut at write %d", cut)
					}
					if !happened {
						if cut < 3 {
							b.Error("nothing was written")
						}
						return
					}
				}
			})
		})
	}
}
