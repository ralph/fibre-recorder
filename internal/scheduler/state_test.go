package scheduler

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"fibre-recorder/internal/auth"
	"fibre-recorder/internal/config"
	"fibre-recorder/internal/finalize"
	"fibre-recorder/internal/library"
	"fibre-recorder/internal/playback"
	"fibre-recorder/internal/recorder"
)

// The spec has the same steps.
func TestStepsInSpec(t *testing.T) {
	specs, _ := filepath.Glob("../../docs/specs/*-fibre-recorder-design.md")
	if len(specs) != 1 {
		t.Fatal(specs)
	}
	spec, err := os.ReadFile(specs[0])
	if err != nil {
		t.Fatal(err)
	}
	var want, got []string
	for s, way := range steps {
		from := "`" + strings.Join(strs(way.from), "`, `") + "`"
		want = append(want, fmt.Sprintf("| `%s` | %s | `%s` |", s, from, way.to))
	}
	_, table, _ := strings.Cut(string(spec), "| Step | From | To |")
	for line := range strings.Lines(table) {
		if m := regexp.MustCompile("^\\| `\\w+` \\| [^|]+ \\| `\\w+` \\|").FindString(line); m != "" {
			got = append(got, m)
		} else if len(got) > 0 {
			break
		}
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("the spec has\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func strs[T ~string](list []T) (out []string) {
	for _, s := range list {
		out = append(out, string(s))
	}
	return out
}

// Only take changes a recording's state, outcome and finish, so that steps
// has all there is and every change is written down (lapse only reads it
// as time has moved on).
func TestOnlyTake(t *testing.T) {
	allowed := map[string][]string{"take": {"State", "Outcome", "FinishedAt"}, "lapse": {"State"}}
	files, _ := filepath.Glob("*.go")
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				as, ok := n.(*ast.AssignStmt)
				if !ok {
					return true
				}
				for _, lhs := range as.Lhs {
					sel, ok := lhs.(*ast.SelectorExpr)
					if !ok || !slices.Contains([]string{"State", "Outcome", "FinishedAt"}, sel.Sel.Name) {
						continue
					}
					if f != "state.go" || !slices.Contains(allowed[fn.Name.Name], sel.Sel.Name) {
						t.Errorf("%s: %s sets %s", fset.Position(as.Pos()), fn.Name.Name, sel.Sel.Name)
					}
				}
				return true
			})
		}
		if b, _ := os.ReadFile(f); regexp.MustCompile(`UPDATE recordings SET (state|outcome|finished_at)`).Match(b) {
			t.Errorf("%s writes the state in SQL", f)
		}
	}
}

// Every state leads to the end, and what clients see of it fits.
func TestStates(t *testing.T) {
	track := []recorder.Track{{}}
	for state, want := range map[State]string{
		StateScheduled: "scheduled: edit cancel delete",
		StateWaiting:   "scheduled: edit cancel delete",
		StateRecording: "recording: extend cancel play",
		StateEnding:    "finalizing: delete play",
		StateJoining:   "finalizing: delete play, making",
		StatePending:   "partial: delete play, waiting",
		StateTidying:   "partial: delete play, ready",
		StateDone:      "partial: delete play, ready",
		StateDeleting:  "deleting: ",
	} {
		r := &Recording{State: state, Outcome: recorder.Partial}
		if !r.planned() {
			r.Tracks = track
		}
		if state == StateTidying || state == StateDone || state == StateDeleting {
			r.Parts = []finalize.Part{{}}
		}
		got := string(r.Status()) + ": " + strings.Join(strs(r.Actions()), " ")
		if f := r.Files(); f != "" {
			got += ", " + string(f)
		}
		if got != want {
			t.Errorf("%s: %q, want %q", state, got, want)
		}
		if !slices.Contains(Statuses, r.Status()) {
			t.Errorf("%s isn't listed", r.Status())
		}
		leaves := false
		for s, way := range steps {
			leaves = leaves || r.can(s) && way.to != state
		}
		if leaves == (state == StateDeleting) {
			t.Errorf("%s leads somewhere: %v", state, leaves)
		}
	}
	for _, o := range []recorder.Outcome{recorder.Failed, Cancelled} {
		if r := (&Recording{State: StateDone, Outcome: o, Tracks: track}); r.PlaybackAvailable() || string(r.Status()) != string(o) {
			t.Errorf("%+v", r)
		}
	}
}

// The library asks in SQL what claims says.
func TestPlaylistInUse(t *testing.T) {
	onBench(t, func(b *bench) {
		var recs []*Recording
		for i := range 9 {
			recs = append(recs, b.create(Request{ChannelID: b.channels["One"], Start: b.t0.Add(time.Duration(i+1) * 5 * time.Hour), End: b.t0.Add(time.Duration(i+1)*5*time.Hour + time.Hour)}))
		}
		b.stop()
		var want []string
		for i, state := range []State{StateScheduled, StateWaiting, StateRecording, StateEnding, StateJoining, StatePending, StateTidying, StateDone, StateDeleting} {
			status := (&Recording{State: state}).Status()
			if _, err := b.st.DB().Exec(`UPDATE recordings SET state = ?, status = ? WHERE id = ?`, string(state), string(status), recs[i].ID); err != nil {
				b.Fatal(err)
			}
			if b.must(recs[i]).claims() {
				want = append(want, recs[i].ID)
			}
		}
		var used *library.InUseError
		if err := b.lib.Delete(b.Context(), auth.Admin, b.list); !errors.As(err, &used) || !slices.Equal(used.Recordings, want) {
			b.Errorf("%v, want %s", err, want)
		}
	})
}

// The filter of the list agrees with what the list says, also if nobody has
// written yet that a recording's time is over.
func TestFilter(t *testing.T) {
	onBench(t, func(b *bench) {
		b.create(Request{ChannelID: b.channels["One"], Now: true, Duration: time.Minute})
		b.stop()
		for _, want := range []Status{StatusRecording, StatusFinalizing} {
			for _, status := range Statuses {
				got, err := b.s.List(b.Context(), auth.Admin, Filter{Statuses: []Status{status}}, "", 10)
				if err != nil || len(got) > 0 != (status == want) || len(got) > 0 && got[0].Status() != want {
					b.Errorf("%s: %+v, %v", status, got, err)
				}
			}
			time.Sleep(time.Minute)
		}
	})
}

// What is left to write after the end is no reason to call it partial.
func TestStopAtTheEnd(t *testing.T) {
	onBench(t, func(b *bench) {
		b.lag = time.Minute
		r := b.create(Request{ChannelID: b.channels["One"], Now: true, Duration: time.Hour})
		b.goTo("01:00:05")
		got, err := b.s.Cancel(b.Context(), auth.Admin, r.ID)
		if err != nil || got.Status() != StatusFinalizing || !got.StoppedAt.IsZero() {
			b.Errorf("%+v, %v", got, err)
		}
		if _, err := b.s.Update(b.Context(), auth.Admin, r.ID, Change{End: new(b.at("02:00"))}); !errors.Is(err, ErrState) {
			b.Error(err)
		}
		b.goTo("01:03")
		b.expect(r, "completed", "scheduled started finished")
		if _, err := b.s.Cancel(b.Context(), auth.Admin, r.ID); !errors.Is(err, ErrState) {
			b.Error(err)
		}
	})
}

func TestPhase(t *testing.T) {
	onBench(t, func(b *bench) {
		b.set(func(c *config.Recording) { c.MaxConcurrent = 1 })
		b.guide("one 01:00 02:00 Film", "two 03:00 04:00 Show")
		film, show := b.book("One 01:00 Film"), b.book("Two 03:00 Show")
		b.guide("one 01:00 02:00 Film", "two 01:30 02:30 Show")
		phases := func(want ...recorder.Phase) {
			b.Helper()
			var got []recorder.Phase
			all, err := b.s.List(b.Context(), auth.Admin, Filter{}, "", 10)
			if err != nil {
				b.Fatal(err)
			}
			for _, r := range all {
				got = append(got, r.Phase)
				if one, _ := b.get(r); one.Phase != r.Phase {
					b.Errorf("%q in the list, %q alone", r.Phase, one.Phase)
				}
			}
			if !slices.Equal(got, want) {
				b.Errorf("%q, want %q", got, want)
			}
		}
		phases("", "")
		b.goTo("01:45")
		phases(recorder.Capturing, Waiting)
		b.expect(show, "scheduled", "scheduled moved_by_guide conflict")
		b.goTo("02:02")
		b.expect(film, "completed", "scheduled started conflict finished")
		phases("", recorder.Capturing)
		b.dead = true
		b.stop()
		b.start()
		phases("", recorder.Interrupted)
	})
}

// A recording whose files can't be deleted is deleted once they can.
func TestDeleteLater(t *testing.T) {
	needsPermissions(t)
	onBench(t, func(b *bench) {
		w := &walk{bench: b}
		deleting := func(id string) {
			b.Helper()
			left, err := b.s.Delete(b.Context(), auth.Admin, id)
			if err != nil || left == nil || left.Status() != StatusDeleting || left.PlaybackAvailable() || len(left.Actions()) > 0 {
				b.Fatalf("%+v, %v", left, err)
			}
			if _, err := b.s.Cancel(b.Context(), auth.Admin, id); !errors.Is(err, ErrState) {
				b.Error(err)
			}
			if _, err := b.s.Update(b.Context(), auth.Admin, id, Change{Title: new("x")}); !errors.Is(err, ErrState) {
				b.Error(err)
			}
			got, err := b.s.List(b.Context(), auth.Admin, Filter{Statuses: []Status{StatusDeleting}}, "", 10)
			if err != nil || len(got) != 1 || got[0].ID != id {
				b.Errorf("%+v, %v", got, err)
			}
			if got, err = b.s.List(b.Context(), auth.Admin, Filter{Statuses: []Status{StatusCompleted, StatusPartial}}, "", 10); err != nil || len(got) != 0 {
				b.Errorf("%+v, %v", got, err)
			}
		}
		gone := func(id string) {
			b.Helper()
			if _, _, err := b.s.Get(b.Context(), auth.Admin, id); !errors.Is(err, ErrNotFound) {
				b.Errorf("%v", err)
			}
		}
		req := Request{ChannelID: b.channels["One"], Now: true, Duration: time.Minute}
		r, _, err := b.s.Create(b.Context(), auth.Admin, req, "key")
		if err != nil {
			b.Fatal(err)
		}
		b.goTo("00:05")
		r = b.must(r)
		w.setStuck(r, true)
		deleting(r.ID)
		if _, _, err := b.s.Create(b.Context(), auth.Admin, req, "key"); !errors.Is(err, ErrKeyReused) {
			b.Error(err)
		}
		b.goTo("00:06")
		b.stop()
		b.start()
		deleting(r.ID)
		w.setStuck(r, false)
		b.goTo("00:07")
		gone(r.ID)

		// Less and less often.
		r = b.create(req)
		b.goTo("00:10")
		r = b.must(r)
		w.setStuck(r, true)
		b.logs.Reset()
		deleting(r.ID)
		b.goTo("06:10")
		if n := strings.Count(b.logs.String(), "can't be deleted yet"); n < 8 || n > 14 {
			b.Errorf("tried %d times in six hours", n)
		}
		w.setStuck(r, false)
		b.goTo("07:15")
		gone(r.ID)

		// At once when asked again.
		r = b.create(req)
		b.goTo("07:20")
		r = b.must(r)
		w.setStuck(r, true)
		deleting(r.ID)
		w.setStuck(r, false)
		if err := b.delete(r.ID); err != nil {
			b.Error(err)
		}
		gone(r.ID)
	})
}

// Files whose disk is away aren't deleted.
func TestDeleteWithoutDisk(t *testing.T) {
	onBench(t, func(b *bench) {
		r := b.create(Request{ChannelID: b.channels["One"], Now: true, Duration: time.Minute})
		b.goTo("00:05")
		r = b.must(r)
		disk := b.cfg.Paths.Recordings
		if err := errors.Join(os.Rename(disk, disk+"-away"), os.Mkdir(disk, 0o755)); err != nil {
			b.Fatal(err)
		}
		if err := b.delete(r.ID); !errors.Is(err, errLeft) {
			b.Error(err)
		}
		if err := errors.Join(os.Remove(disk), os.Rename(disk+"-away", disk)); err != nil {
			b.Fatal(err)
		}
		b.goTo("00:06")
		if _, _, err := b.s.Get(b.Context(), auth.Admin, r.ID); !errors.Is(err, ErrNotFound) {
			b.Error(err)
		}
		if _, err := os.Stat(b.s.folder(r)); !errors.Is(err, os.ErrNotExist) {
			b.Error("the files are still there")
		}
	})
}

// What there is so far is told as it is, not as it was stored.
func TestProgressIsLive(t *testing.T) {
	onBench(t, func(b *bench) {
		b.s.statusEvery = time.Hour
		r := b.create(Request{ChannelID: b.channels["One"], Now: true, Duration: time.Hour})
		b.goTo("00:30")
		if got := b.must(r); !got.allows(ActionPlay) || got.Duration < 29*time.Minute {
			b.Errorf("%+v", got)
		}
	})
}

// Nobody has to wait for a recording's files to delete it.
func TestDeleteWhileFinalizing(t *testing.T) {
	onBench(t, func(b *bench) {
		b.lag = 10 * time.Second
		b.finalizer(func(f *fakeFinalizer) { f.takes = time.Hour })
		for _, wait := range []time.Duration{time.Second, time.Minute} {
			r := b.create(Request{ChannelID: b.channels["One"], Now: true, Duration: time.Hour})
			time.Sleep(time.Minute)
			if _, err := b.s.Cancel(b.Context(), auth.Admin, r.ID); err != nil {
				b.Fatal(err)
			}
			time.Sleep(wait)
			synctest.Wait()
			dir := filepath.Join(b.cfg.Paths.Recordings, b.must(r).Dir)
			if _, err := b.viewers.Create(playback.Recording{ID: r.ID, Dir: b.must(r).Dir}, ""); err != nil {
				b.Fatal(err)
			}
			go func() {
				time.Sleep(time.Second) // the capture still writes
				if b.viewers.Watched(r.ID) {
					b.Error("somebody still watches it")
				}
			}()
			if err := b.delete(r.ID); err != nil {
				b.Error(err)
			}
			time.Sleep(time.Second)
			if c := b.started()[len(b.started())-1]; !closed(c.Done()) {
				b.Error("it's still recording")
			}
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				b.Error("the files are still there")
			}
		}
	})
}

// What pass has read may be deleted before it starts to work on it.
func TestDeleteWhileStarting(t *testing.T) {
	onBench(t, func(b *bench) {
		b.finalizer(func(f *fakeFinalizer) { f.pending, f.waits = finalize.ErrNoSpace, time.Hour })
		r := b.create(Request{ChannelID: b.channels["One"], Now: true, Duration: time.Minute})
		b.goTo("00:05")
		b.stop()
		b.s = New(b.s.Options)
		commits := 0
		b.s.commit = func(tx *sql.Tx) error {
			err := tx.Commit()
			if commits++; commits == 1 { // pass has read it, and goes on afterwards
				err = cmp.Or(err, b.delete(r.ID))
			}
			return err
		}
		if _, err := b.s.pass(b.Context()); err != nil {
			b.Fatal(err)
		}
		if _, _, err := b.s.Get(b.Context(), auth.Admin, r.ID); !errors.Is(err, ErrNotFound) {
			b.Error(err)
		}
		for _, j := range b.s.jobs {
			if !j.over() {
				b.Error("somebody works on it")
			}
		}
		b.stop = func() {}
	})
}
