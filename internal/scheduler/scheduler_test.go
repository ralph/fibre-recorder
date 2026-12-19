package scheduler

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ralph/fibre-recorder/internal/auth"
	"github.com/ralph/fibre-recorder/internal/config"
	"github.com/ralph/fibre-recorder/internal/finalize"
	"github.com/ralph/fibre-recorder/internal/library"
	"github.com/ralph/fibre-recorder/internal/playback"
	"github.com/ralph/fibre-recorder/internal/recorder"
	"github.com/ralph/fibre-recorder/internal/store"
)

func TestProgramme(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 20:15 21:45 Film")
		r := b.book("One 20:15 Film")
		b.window(r, "20:13:00-21:55:00")
		b.skipTo("20:00")
		b.goTo("20:12:29")
		b.expect(r, "scheduled", "scheduled")
		b.goTo("20:12:30") // half a minute to connect
		got := b.expect(r, "recording", "scheduled started")
		if j := b.started()[0].job; !j.Start.Equal(b.at("20:13")) || !j.End.Equal(b.at("21:55")) || j.Source == nil {
			b.Errorf("job %+v", j)
		}
		if !strings.HasPrefix(got.Dir, "2000/One - Film - 2000-01-01 ") {
			b.Errorf("%+v", got)
		}
		b.goTo("20:30")
		if got, _ = b.get(r); !got.PlaybackAvailable() || !got.ApplePlayable || got.Duration < 17*time.Minute || got.Bytes == 0 || len(got.Tracks) != 1 {
			b.Errorf("%+v", got)
		}
		// Its tracks are stored; its duration and size only at the end.
		var stored struct {
			millis, bytes int64
			tracks        string
		}
		if err := b.st.DB().QueryRow(`SELECT duration_ms, bytes, tracks FROM recordings WHERE id = ?`, r.ID).Scan(&stored.millis, &stored.bytes, &stored.tracks); err != nil || stored.millis != 0 || stored.bytes != 0 || stored.tracks == "[]" {
			b.Errorf("stored while recording: %+v %v", stored, err)
		}
		b.goTo("21:55")
		if got := b.expect(r, "finalizing", "scheduled started"); got.State != StateEnding || got.Duration < time.Hour || got.Bytes == 0 {
			b.Errorf("ending, as the capture has it: %+v", got) // not as stored, which it is when it ends
		}
		b.goTo("21:55:02")
		if got := b.expect(r, "finalizing", "scheduled started"); got.State != StateJoining {
			b.Errorf("%+v", got)
		}
		b.goTo("21:55:10")
		got = b.expect(r, "completed", "scheduled started finished")
		if len(got.Parts) != 1 || got.Duration != time.Minute || got.Bytes != 5 || got.State != StateDone || !got.PlaybackAvailable() || !got.FinishedAt.Equal(b.at("21:55:03")) {
			b.Errorf("%+v", got)
		}
		if f := b.files(r); f != "index.m3u8 recording.json recording.mp4 thumbnail.jpg" {
			b.Errorf("files: %s", f)
		}
		if i := b.fin.jobs[0].Info; i.Title != "Film" || i.Channel != "One" || i.Programme.Title != "Film" || i.Outcome != recorder.Completed || !i.Start.Equal(b.at("20:13")) {
			b.Errorf("info %+v", i)
		}
	})
}

// Run writes nothing while there's nothing to do: the disks may sleep.
func TestQuiet(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 20:15 21:45 Film")
		b.book("One 20:15 Film")
		b.goTo("00:10")
		changes := func() (n int) {
			if err := b.st.DB().QueryRow(`PRAGMA data_version`).Scan(&n); err != nil {
				b.Fatal(err)
			}
			return n
		}
		before, _ := os.Stat(filepath.Join(b.dir, "fr.db-wal"))
		n := changes()
		b.goTo("03:00")
		after, _ := os.Stat(filepath.Join(b.dir, "fr.db-wal"))
		if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || changes() != n {
			b.Error("the database was written")
		}
	})
}

func TestNow(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 20:15 21:45 Film", "two 20:15 21:00 Show")
		b.skipTo("20:40")
		one := b.create(Request{ChannelID: b.channels["One"], Now: true})
		b.window(one, "20:40:00-21:55:00")
		b.expect(one, "recording", "scheduled started")
		two := b.create(Request{ChannelID: b.channels["Two"], Now: true, Duration: 30 * time.Minute})
		b.window(two, "20:40:00-21:10:00")
		if got, _ := b.get(two); got.FollowGuide || got.Title != "Show" || got.Programme == nil {
			b.Errorf("%+v", got)
		}
		b.goTo("21:00")
		b.guide("one 20:15 22:10 Film")
		b.goTo("21:11")
		b.expect(two, "completed", "scheduled started finished")
		b.window(one, "20:40:00-22:20:00")
		three := b.create(Request{ChannelID: b.channels["Three"], Now: true})
		b.window(three, "21:11:00-22:11:00")
		if got := b.expect(three, "recording", "scheduled started"); got.Title != "Three" || got.Origin != Now || got.FollowGuide {
			b.Errorf("%+v", got)
		}
		b.goTo("22:30")
		b.expect(one, "completed", "scheduled started moved_by_guide finished")
	})
}

func TestConflict(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 20:15 21:45 Film", "two 20:15 21:45 Show", "three 21:00 22:00 News", "three 21:45 22:00 Late")
		one, two := b.book("One 20:15 Film"), b.book("Two 20:15 Show")
		_, _, err := b.s.Create(b.Context(), auth.Admin, Request{ChannelID: b.channels["Three"], Programme: &ProgrammeRef{b.at("21:00"), "News"}}, "")
		var c *ConflictError
		if !errors.As(err, &c) || len(c.Recordings) != 2 || c.Recordings[0].ID != one.ID || c.Recordings[1].ID != two.ID {
			b.Fatalf("%v", err)
		}
		if all, _ := b.s.List(b.Context(), auth.Admin, Filter{}, "", 10); len(all) != 2 {
			b.Errorf("%d recordings", len(all))
		}
		late := b.book("Three 21:45 Late")
		b.window(one, "20:13:00-21:44:30")
		b.window(two, "20:13:00-21:55:00")
		b.window(late, "21:45:00-22:10:00")
		// One that would take another one's place is refused as well.
		_, _, err = b.s.Create(b.Context(), auth.Admin, Request{ChannelID: b.channels["One"], Start: b.at("19:00"), End: b.at("20:30")}, "")
		if !errors.As(err, &c) || len(c.Recordings) == 0 {
			b.Errorf("%v", err)
		}
		// Without the late one, there's all of the padding again.
		if _, err := b.s.Cancel(b.Context(), auth.Admin, late.ID); err != nil {
			b.Fatal(err)
		}
		synctest.Wait()
		b.window(one, "20:13:00-21:55:00")
		b.expect(late, "cancelled", "scheduled conflict cancelled")
		b.skipTo("20:00")
		b.goTo("22:00")
		b.expect(one, "completed", "scheduled conflict started finished")
	})
}

// With one connection, one recording lets go before the next one connects.
func TestOneConnection(t *testing.T) {
	onBench(t, func(b *bench) {
		limit := 1
		if _, err := b.lib.Update(b.Context(), auth.Admin, b.list, library.Input{ConnectionLimit: &limit}); err != nil {
			b.Fatal(err)
		}
		b.guide("one 20:15 21:45 Film", "two 21:45 22:30 Show")
		one, two := b.book("One 20:15 Film"), b.book("Two 21:45 Show")
		b.lag = 12 * time.Second
		b.skipTo("20:00")
		b.goTo("21:44:41")
		b.expect(one, "finalizing", "scheduled conflict started")
		b.expect(two, "scheduled", "scheduled conflict")
		b.goTo("21:44:42")
		b.expect(two, "recording", "scheduled conflict started")
		b.goTo("23:00")
		b.expect(one, "completed", "scheduled conflict started finished")
		b.expect(two, "completed", "scheduled conflict started finished")
	})
}

// The guide moves a programme on top of others: it starts when there's room.
func TestWaits(t *testing.T) {
	onBench(t, func(b *bench) {
		b.set(func(c *config.Recording) { c.MaxConcurrent = 1 })
		b.guide("one 20:15 21:45 Film", "two 22:00 23:00 Show")
		one, two := b.book("One 20:15 Film"), b.book("Two 22:00 Show")
		b.guide("one 20:15 21:45 Film", "two 21:00 23:00 Show")
		b.skipTo("20:00")
		b.goTo("21:30")
		b.expect(one, "recording", "scheduled started")
		b.expect(two, "scheduled", "scheduled moved_by_guide conflict")
		// The film's padding isn't worth as much as the show.
		b.goTo("21:46")
		b.expect(one, "completed", "scheduled started conflict finished")
		b.expect(two, "recording", "scheduled moved_by_guide conflict started")
		b.goTo("23:30")
		b.expect(two, "partial conflict", "scheduled moved_by_guide conflict started finished")
	})
}

// What has waited for a place and is moved to later isn't late.
func TestWaitsAndMoves(t *testing.T) {
	onBench(t, func(b *bench) {
		b.set(func(c *config.Recording) { c.MaxConcurrent = 1 })
		b.guide("one 01:00 02:00 Film", "two 03:00 03:30 Show")
		b.book("One 01:00 Film")
		show := b.book("Two 03:00 Show")
		b.guide("one 01:00 02:00 Film", "two 01:20 01:50 Show")
		b.goTo("01:30")
		if got := b.expect(show, "scheduled", "scheduled moved_by_guide conflict"); got.State != StateWaiting {
			b.Errorf("%+v", got)
		}
		b.guide("one 01:00 02:00 Film", "two 02:30 03:00 Show")
		b.goTo("02:20")
		if got := b.expect(show, "scheduled", "scheduled moved_by_guide conflict moved_by_guide"); got.State != StateScheduled {
			b.Errorf("%+v", got)
		}
		b.goTo("03:15")
		b.expect(show, "completed", "scheduled moved_by_guide conflict moved_by_guide started finished")
	})
}

func TestNeverGetsAPlace(t *testing.T) {
	onBench(t, func(b *bench) {
		b.set(func(c *config.Recording) { c.MaxConcurrent = 1 })
		b.guide("one 20:15 23:45 Film", "two 00:30 01:00 Show")
		b.book("One 20:15 Film")
		two := b.create(Request{ChannelID: b.channels["Two"], Start: b.at("10:00"), End: b.at("11:00")})
		if _, err := b.st.DB().Exec(`UPDATE recordings SET start_at = ?, end_at = ? WHERE id = ?`, when(b.at("21:00")), when(b.at("22:00")), two.ID); err != nil {
			b.Fatal(err)
		}
		b.skipTo("20:00")
		b.goTo("22:11")
		got := b.expect(two, "failed conflict", "scheduled conflict failed")
		if got.State != StateDone {
			b.Errorf("%+v", got)
		}
	})
}

func TestRestart(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 20:15 21:45 Film", "two 10:00 11:00 Show", "three 20:15 20:30 News")
		film, show, news := b.book("One 20:15 Film"), b.book("Two 10:00 Show"), b.book("Three 20:15 News")
		b.goTo("09:00")
		b.stop()
		b.goTo("12:00")
		b.start()
		b.expect(show, "failed missed", "scheduled failed")

		b.skipTo("20:00")
		b.goTo("20:20")
		b.stop() // in the middle of the film and the news
		if got, _ := b.get(film); got.State != StateRecording || !got.PlaybackAvailable() {
			b.Errorf("%+v", got)
		}
		b.goTo("20:50")
		b.start()
		b.expect(film, "recording", "scheduled started started")
		last := b.started()[len(b.started())-2:]
		if last[0].job.Dir != b.started()[0].job.Dir && last[0].job.Dir != b.started()[1].job.Dir || !last[0].job.Start.Equal(b.at("20:13")) {
			b.Errorf("%+v", last[0].job)
		}
		b.goTo("20:51")
		b.expect(news, "completed", "scheduled started finished")
		b.goTo("22:00")
		b.expect(film, "completed", "scheduled started started finished")
	})
}

// Whenever the server stops after the capture, the recording gets its files.
func TestRestartWhileFinalizing(t *testing.T) {
	onBench(t, func(b *bench) {
		b.finalizer(func(f *fakeFinalizer) { f.takes = time.Minute })
		r := b.create(Request{ChannelID: b.channels["One"], Now: true, Duration: time.Hour})
		b.goTo("00:30")
		if _, err := b.s.Cancel(b.Context(), auth.Admin, r.ID); err != nil {
			b.Fatal(err)
		}
		b.goTo("00:30:30")
		b.expect(r, "finalizing stopped_by_user", "scheduled started stopped")
		b.stop()
		b.start()
		b.expect(r, "finalizing stopped_by_user", "scheduled started stopped")
		b.finalizer(func(f *fakeFinalizer) { f.noThumb = true })
		b.goTo("00:33")
		b.expect(r, "partial stopped_by_user", "scheduled started stopped finished")
		if f := b.files(r); f != "index.m3u8 recording.json recording.mp4" || b.must(r).State != StateTidying {
			b.Errorf("files: %s", f)
		}
		b.finalizer(func(f *fakeFinalizer) { f.noThumb = false })
		b.stop()
		b.start()
		b.goTo("00:34")
		if f := b.files(r); f != "index.m3u8 recording.json recording.mp4 thumbnail.jpg" {
			b.Errorf("files: %s", f)
		}
		if got, _ := b.get(r); got.State != StateDone || len(b.fin.jobs) != 2 {
			b.Errorf("%+v, %d jobs", got, len(b.fin.jobs))
		}
	})
}

// A recording that was stopped right before the server was stays stopped.
func TestRestartAfterStop(t *testing.T) {
	onBench(t, func(b *bench) {
		r := b.create(Request{ChannelID: b.channels["One"], Now: true, Duration: time.Hour})
		b.goTo("00:30")
		b.stop()
		if _, err := b.s.Cancel(b.Context(), auth.Admin, r.ID); err != nil {
			b.Fatal(err)
		}
		b.start()
		b.goTo("00:30:10")
		b.expect(r, "partial stopped_by_user", "scheduled started stopped finished")
	})
}

func TestStopAndCancel(t *testing.T) {
	onBench(t, func(b *bench) {
		r := b.create(Request{ChannelID: b.channels["One"], Now: true})
		b.goTo("00:10")
		if err := b.delete(r.ID); !errors.Is(err, ErrState) {
			b.Errorf("delete: %v", err)
		}
		for range 2 {
			got, err := b.s.Cancel(b.Context(), auth.Admin, r.ID)
			if err != nil || !got.StoppedAt.Equal(b.at("00:10")) {
				b.Errorf("%+v, %v", got, err)
			}
		}
		b.goTo("00:11")
		b.expect(r, "partial stopped_by_user", "scheduled started stopped finished")
		if _, err := b.s.Cancel(b.Context(), auth.Admin, r.ID); err != nil {
			b.Error(err) // it was
		}
		dir := filepath.Join(b.cfg.Paths.Recordings, b.must(r).Dir)
		if err := b.delete(r.ID); err != nil {
			b.Fatal(err)
		}
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			b.Error("the files are still there")
		}
		if _, _, err := b.s.Get(b.Context(), auth.Admin, r.ID); !errors.Is(err, ErrNotFound) {
			b.Error(err)
		}

		// Without media there's nothing to keep.
		b.dead = true
		r = b.create(Request{ChannelID: b.channels["One"], Now: true})
		b.goTo("00:20")
		dir = filepath.Join(b.cfg.Paths.Recordings, b.must(r).Dir)
		if _, err := b.s.Cancel(b.Context(), auth.Admin, r.ID); err != nil {
			b.Fatal(err)
		}
		b.goTo("00:21")
		b.expect(r, "cancelled", "scheduled stopped cancelled")
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			b.Error("the empty folder is still there")
		}
		// And a recording that doesn't work fails.
		r = b.create(Request{ChannelID: b.channels["One"], Now: true, Duration: time.Minute})
		b.goTo("00:23")
		b.expect(r, "failed source_unavailable", "scheduled failed")
		if err := b.delete(r.ID); err != nil {
			b.Error(err)
		}
	})
}

func (b *bench) must(r *Recording) *Recording { got, _ := b.get(r); return got }

// What can't be made into a file yet can be played, and deleted.
func TestPendingFiles(t *testing.T) {
	onBench(t, func(b *bench) {
		b.finalizer(func(f *fakeFinalizer) { f.pending, f.waits = finalize.ErrNoSpace, time.Hour })
		one := b.create(Request{ChannelID: b.channels["One"], Now: true, Duration: time.Minute})
		two := b.create(Request{ChannelID: b.channels["Two"], Now: true, Duration: time.Minute})
		b.goTo("00:05")
		got := b.expect(one, "completed", "scheduled started finished mp4_pending")
		if got.State != StatePending || !got.PlaybackAvailable() || len(got.Parts) > 0 {
			b.Errorf("%+v", got)
		}
		if err := b.delete(two.ID); err != nil {
			b.Fatal(err)
		}
		b.stop()
		b.finalizer(func(f *fakeFinalizer) { f.pending = nil })
		b.start()
		b.goTo("00:06")
		got = b.expect(one, "completed", "scheduled started finished mp4_pending")
		if got.State != StateDone || len(got.Parts) != 1 {
			b.Errorf("%+v", got)
		}
	})
}

// A network disk may be there later than the server. A folder that stays
// away is lost.
func TestMissingFolder(t *testing.T) {
	onBench(t, func(b *bench) {
		r := b.create(Request{ChannelID: b.channels["One"], Now: true, Duration: time.Hour})
		b.goTo("00:30")
		b.stop()
		away := b.cfg.Paths.Recordings + "-away"
		if err := os.Rename(b.cfg.Paths.Recordings, away); err != nil {
			b.Fatal(err)
		}
		b.goTo("02:00")
		b.start()
		b.goTo("02:30")
		b.expect(r, "finalizing", "scheduled started")
		if err := os.Rename(away, b.cfg.Paths.Recordings); err != nil {
			b.Fatal(err)
		}
		b.goTo("02:32")
		b.expect(r, "completed", "scheduled started finished")

		r = b.create(Request{ChannelID: b.channels["One"], Now: true, Duration: time.Hour})
		b.goTo("03:00")
		b.stop()
		if err := os.RemoveAll(filepath.Join(b.cfg.Paths.Recordings, b.must(r).Dir)); err != nil {
			b.Fatal(err)
		}
		b.goTo("04:00")
		b.start()
		b.goTo("05:02")
		b.expect(r, "failed internal", "scheduled started failed")
	})
}

func TestFollowsTheGuide(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 20:15 21:45 Film", "two 20:00 20:15 News", "three 20:15 21:00 Soap#S01E05")
		film, news, soap := b.book("One 20:15 Film"), b.book("Two 20:00 News"), b.book("Three 20:15 Soap")
		b.guide("one 20:45 22:15 Film", "two 19:45 20:00 News", "two 20:15 20:30 News", "three 20:15 21:00 Soap#S01E06", "three 21:00 21:45 Soap#S01E05")
		b.goTo("00:02")
		b.window(film, "20:43:00-22:25:00")
		b.window(news, "19:58:00-20:25:00")
		b.window(soap, "20:58:00-21:55:00")
		b.expect(news, "scheduled", "scheduled conflict guide_ambiguous")
		b.goTo("00:04")
		b.expect(news, "scheduled", "scheduled conflict guide_ambiguous") // once
		got := b.expect(film, "scheduled", "scheduled moved_by_guide")
		if !got.Programme.Start.Equal(b.at("20:15")) || !got.Start.Equal(b.at("20:45")) {
			b.Errorf("%+v", got)
		}
		// More than three hours is another showing.
		b.guide("one 23:30 23:50 Film")
		b.goTo("00:06")
		b.window(film, "20:43:00-22:25:00")
	})
}

// While a programme is on, its recording can only get longer, and a repeat
// after it isn't it.
func TestFollowsWhileRecording(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 20:00 20:15 News", "one 21:00 21:15 News")
		r := b.book("One 20:00 News")
		b.skipTo("19:57")
		b.goTo("20:05")
		b.guide("one 21:00 21:15 News")
		b.goTo("20:06")
		b.window(r, "19:58:00-20:25:00")
		b.guide("one 20:00 20:10 News")
		b.goTo("20:07")
		b.window(r, "19:58:00-20:25:00")
		b.guide("one 20:00 20:40 News")
		b.goTo("20:08")
		b.window(r, "19:58:00-20:50:00")
		b.goTo("20:49")
		b.expect(r, "recording", "scheduled started moved_by_guide")
		b.goTo("20:51")
		b.guide("one 20:00 21:40 News")
		b.goTo("20:53")
		b.expect(r, "completed", "scheduled started moved_by_guide finished")
	})
}

// Around a programme that's followed the guide is loaded every half hour.
func TestFreshensTheGuide(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 20:15 21:45 Film", "two 20:15 21:45 Show")
		b.book("One 20:15 Film")
		b.book("Two 20:15 Show")
		defer b.runLibrary()()
		b.skipTo("19:42")
		n := b.net.count(guideURL)
		b.goTo("19:43:30") // 18:00 was the last one
		if got := b.net.count(guideURL) - n; got != 1 {
			b.Errorf("%d loads", got)
		}
		b.goTo("23:00") // 20:13, 20:43, 21:13, 21:43
		if got := b.net.count(guideURL) - n; got != 5 {
			b.Errorf("%d loads", got)
		}
	})
}

// If a stream delivers nothing, its playlist is loaded again, but not all
// the time.
func TestReloadsThePlaylist(t *testing.T) {
	onBench(t, func(b *bench) {
		defer b.runLibrary()()
		b.goTo("01:00")
		n := b.net.count(listURL)
		r := b.must(b.create(Request{ChannelID: b.channels["One"], Now: true}))
		src := b.s.open(r)
		for range 20 { // 404 each time
			if _, err := src.Next(b.Context()); err == nil || strings.Contains(err.Error(), "hunter2") {
				b.Errorf("%v", err)
			}
			time.Sleep(30 * time.Second)
		}
		if got := b.net.count(listURL) - n; got != 2 {
			b.Errorf("%d loads in 10 minutes", got)
		}
	})
}

// What is only cleaned up after a restart takes nobody's place.
func TestCleanupTakesNoPlace(t *testing.T) {
	onBench(t, func(b *bench) {
		b.set(func(c *config.Recording) { c.MaxConcurrent = 1 })
		old := b.create(Request{ChannelID: b.channels["One"], Now: true, Duration: time.Hour})
		b.goTo("00:30")
		b.stop()
		if err := os.RemoveAll(filepath.Join(b.cfg.Paths.Recordings, b.must(old).Dir)); err != nil {
			b.Fatal(err)
		}
		b.goTo("02:00")
		b.start()
		r := b.create(Request{ChannelID: b.channels["Two"], Now: true, Duration: time.Hour})
		b.goTo("02:01")
		b.expect(old, "finalizing", "scheduled started")
		b.expect(r, "recording", "scheduled started")
	})
}

// A database that is locked for long costs no more than that.
func TestLockedDatabase(t *testing.T) {
	onBench(t, func(b *bench) {
		r := b.create(Request{ChannelID: b.channels["One"], Start: b.at("01:00"), End: b.at("02:00"), PaddingBefore: new(time.Duration(0))})
		b.goTo("00:59:29")
		tx, err := b.st.DB().BeginTx(b.Context(), nil)
		if err != nil {
			b.Fatal(err)
		}
		b.goTo("00:59:37")
		if err := tx.Rollback(); err != nil {
			b.Fatal(err)
		}
		b.goTo("00:59:45")
		b.expect(r, "recording", "scheduled started")
	})
}

// A guide that can't be read doesn't keep anything from being recorded.
func TestUnreadableGuide(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 01:00 02:00 Film", "two 01:00 02:00 Show", "one 03:00 04:00 Late")
		film, show := b.book("One 01:00 Film"), b.book("Two 01:00 Show")
		b.stop()
		if _, err := b.st.DB().ExecContext(b.Context(), `UPDATE programmes SET end = 'soon' WHERE title = 'Film'`); err != nil {
			b.Fatal(err)
		}
		b.start()
		b.goTo("01:10")
		b.expect(film, "recording", "scheduled started")
		b.expect(show, "recording", "scheduled started")
		// It's looked at again until that works, not only once it changes.
		late := b.create(Request{ChannelID: b.channels["One"], Programme: &ProgrammeRef{b.at("03:00"), "Late"}})
		end := func(s string) {
			b.Helper()
			if _, err := b.st.DB().ExecContext(b.Context(), `UPDATE programmes SET end = ? WHERE title = 'Late'`, s); err != nil {
				b.Fatal(err)
			}
		}
		end("soon")
		b.stop()
		b.start()
		b.goTo("01:11")
		end(store.Time(b.at("04:30")))
		b.goTo("01:12")
		b.expect(late, "scheduled", "scheduled moved_by_guide")
	})
}

// A later end that comes when the capture has just ended still counts.
func TestLongerAtTheLastMoment(t *testing.T) {
	onBench(t, func(b *bench) {
		r := b.create(Request{ChannelID: b.channels["One"], Now: true, Duration: time.Hour})
		b.goTo("00:30")
		first := b.started()[0]
		first.mu.Lock()
		first.deaf = true
		first.mu.Unlock()
		b.goTo("00:59:59")
		if _, err := b.s.Update(b.Context(), auth.Admin, r.ID, Change{End: new(b.at("02:00"))}); err != nil {
			b.Fatal(err)
		}
		b.goTo("01:30")
		b.expect(r, "recording", "scheduled started changed started")
		if _, err := b.s.Update(b.Context(), auth.Admin, r.ID, Change{End: new(b.at("02:10"))}); err != nil {
			b.Fatal(err)
		}
		b.goTo("02:09")
		b.expect(r, "recording", "scheduled started changed started changed")
		b.goTo("02:11")
		if got := b.expect(r, "completed", "scheduled started changed started changed finished"); len(b.started()) != 2 || got.State != StateDone {
			b.Errorf("%d captures, %+v", len(b.started()), got)
		}
	})
}

// If the later end has passed as well once that's noticed, the rest is missing.
func TestLongerTooLate(t *testing.T) {
	onBench(t, func(b *bench) {
		b.lag = 30 * time.Second
		r := b.create(Request{ChannelID: b.channels["One"], Now: true, Duration: time.Hour})
		b.goTo("00:30")
		first := b.started()[0]
		first.mu.Lock()
		first.deaf = true
		first.mu.Unlock()
		b.goTo("00:59:59")
		if _, err := b.s.Update(b.Context(), auth.Admin, r.ID, Change{End: new(b.at("01:00:20"))}); err != nil {
			b.Fatal(err)
		}
		b.goTo("01:05")
		b.expect(r, "partial gaps", "scheduled started changed finished")
	})
}

// Padding doesn't take the place of somebody who has a right to it.
func TestPaddingAgainstOthers(t *testing.T) {
	onBench(t, func(b *bench) {
		b.set(func(c *config.Recording) { c.MaxConcurrent = 1 })
		b.guide("one 09:30 10:30 Film", "two 12:00 13:00 Show")
		film := b.book("One 09:30 Film")
		show := b.create(Request{ChannelID: b.channels["Two"], Programme: &ProgrammeRef{b.at("12:00"), "Show"}, PaddingBefore: new(time.Hour)})
		b.guide("one 09:30 10:30 Film", "two 10:00 11:00 Show")
		b.skipTo("08:50")
		b.goTo("09:35")
		b.expect(film, "recording", "scheduled started")
		b.expect(show, "scheduled", "scheduled moved_by_guide")
	})
}

// The next showing isn't the same one, even if it starts right at the end.
func TestNextShowing(t *testing.T) {
	onBench(t, func(b *bench) {
		b.guide("one 01:00 01:30 News", "one 01:30 02:00 News")
		r := b.book("One 01:00 News")
		b.goTo("01:10")
		b.guide("one 01:30 02:00 News")
		b.goTo("01:12")
		if got := b.expect(r, "recording", "scheduled started"); !got.End.Equal(b.at("01:30")) {
			b.Errorf("%+v", got)
		}
		// Not even if it's recorded for longer.
		if _, err := b.s.Update(b.Context(), auth.Admin, r.ID, Change{End: new(b.at("01:40"))}); err != nil {
			b.Fatal(err)
		}
		b.guide("one 01:30 02:01 News")
		b.goTo("01:14")
		if got := b.expect(r, "recording", "scheduled started changed"); !got.End.Equal(b.at("01:40")) {
			b.Errorf("%+v", got)
		}
	})
}

// The runs stay while somebody watches them, and hold nothing else up.
func TestReleasedRuns(t *testing.T) {
	onBench(t, func(b *bench) {
		watch := func(at string) (id, token string) {
			b.Helper()
			r := b.create(Request{ChannelID: b.channels["One"], Now: true, Duration: time.Hour})
			b.goTo(at)
			s, err := b.viewers.Create(playback.Recording{ID: r.ID, Dir: b.must(r).Dir}, "")
			if err != nil {
				b.Fatal(err)
			}
			return r.ID, s.Token
		}
		// play asks for a part every minute.
		play := func(token string, from, to int) {
			b.Helper()
			for m := from; m <= to; m++ {
				b.goTo(fmt.Sprintf("%02d:%02d", m/60, m%60))
				f, err := b.viewers.File(token, "001/seg-00000.m4s", func() {})
				if err != nil {
					b.Fatal(err)
				}
				f.Close()
			}
		}
		id, token := watch("00:30")
		r := &Recording{ID: id}
		play(token, 31, 70) // past the end
		b.expect(r, "completed", "scheduled started finished")
		if f := b.files(r); f != "index.m3u8 recording.json recording.mp4 runs thumbnail.jpg" {
			b.Errorf("files: %s", f)
		}
		b.goTo("01:17") // then it's paused, and doesn't keep them
		if f := b.files(r); strings.Contains(f, "runs") || b.must(r).State != StateDone {
			b.Errorf("files: %s", f)
		}
		if _, err := b.viewers.File(token, "index.m3u8", func() {}); err == nil {
			b.Error("the session plays on without its runs")
		}
		// A new one plays the files.
		again, err := b.viewers.Create(playback.Recording{ID: id, Dir: b.must(r).Dir}, "")
		if err != nil || again.Live {
			b.Fatalf("%+v, %v", again, err)
		}
		f, err := b.viewers.File(again.Token, "recording.mp4", func() {})
		if err != nil {
			b.Fatal(err)
		}
		f.Close()

		// It can be deleted all the same, while its runs are played.
		id, token = watch("01:30")
		play(token, 91, 140)
		if f := b.files(&Recording{ID: id}); !strings.Contains(f, "runs") {
			b.Errorf("files: %s", f)
		}
		if err := b.delete(id); err != nil {
			b.Fatal(err)
		}
		if _, err := b.viewers.File(token, "index.m3u8", func() {}); err == nil || b.viewers.RunsPlayed(id) {
			b.Error("it's watched after it was deleted")
		}
	})
}
