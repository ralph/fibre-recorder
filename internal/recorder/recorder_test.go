package recorder

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ralph/fibre-recorder/internal/egress"
	"github.com/ralph/fibre-recorder/internal/ffmpeg"
	"github.com/ralph/fibre-recorder/internal/source"
	"github.com/ralph/fibre-recorder/internal/testutil/streams"
)

const sec = time.Second

// bubble runs f on fake time.
func bubble(t *testing.T, f func(t *testing.T, dir string)) {
	t.Helper()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) { f(t, dir) })
}

func TestComplete(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, 31*sec, times(6, media(6*sec)))
		res := b.run()
		b.expect(res, Completed, "", "started")
		if res.Duration != 30*sec || res.Bytes != 10 || !res.ApplePlayable || res.Missing != sec {
			t.Errorf("result %+v", res)
		}
		if now := time.Since(b.start); now > 32*sec {
			t.Errorf("ended after %v", now)
		}
		want := "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:8\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:EVENT\n#EXT-X-INDEPENDENT-SEGMENTS\n#EXT-X-START:TIME-OFFSET=0,PRECISE=YES\n" +
			"#EXT-X-MAP:URI=\"001/init.mp4\"\n#EXT-X-PROGRAM-DATE-TIME:" + b.start.UTC().Format("2006-01-02T15:04:05.000Z") + "\n"
		for i := range 5 {
			want += fmt.Sprintf("#EXTINF:6.000000,\n001/seg-%05d.m4s\n", i)
		}
		if got := b.playlist(); got != want+"#EXT-X-ENDLIST\n" {
			t.Errorf("playlist:\n%s", got)
		}
		runs, err := LoadRuns(dir)
		if err != nil || len(runs) != 1 || runs[0].Duration() != 30*sec || !runs[0].StartedAt.Equal(b.start) || runs[0].Tracks[0].Codec != "h264" {
			t.Errorf("runs %+v, %v", runs, err)
		}
		if b.src.closed == 0 {
			t.Error("the source is still open")
		}
	})
}

func TestGap(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, 90*sec, steps(
			times(3, media(6*sec)), // until 18 s
			failure(15*sec),        // 33 s
			failure(2*sec),         // tried at 34 s
			reopened(media(6*sec)), // tried at 38 s, there at 44 s: 20 s are missing
			times(20, media(6*sec))))
		res := b.run()
		b.expect(res, Partial, "gaps", "started", "reconnected [after:connection refused]", "gap [seconds:20]")
		if res.Missing.Round(sec) < 20*sec || res.Missing > 27*sec {
			t.Errorf("missing %v", res.Missing)
		}
		if !strings.Contains(b.playlist(), "001/seg-00002.m4s\n#EXT-X-DISCONTINUITY\n#EXT-X-MAP:URI=\"002/init.mp4\"\n") {
			t.Errorf("playlist:\n%s", b.playlist())
		}
	})
}

// Stage A knows how much is missing better than the clock: ffmpeg kept the
// hole a segment that couldn't be loaded left.
// A hole that ffmpeg kept in an HLS stream is a gap.
func TestKnownGap(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		list := step{Chunk: source.Chunk{Playlist: []byte("#EXTM3U\n"), Boundary: true}}
		b := newBench(t, dir, 40*sec, []step{list})
		b.rec.Proxy = &fakeProxy{}
		b.runner.hls = []string{"h264 1280;6s", "h264 1280;6s", "h264 1280;+4s 6s", "h264 1280;6s"}
		b.expect(b.run(), Partial, "gaps", "started", "gap [seconds:4]")
	})
}

// A jump in MPEG-TS that Go pipes in is the stream's own: nothing is lost.
func TestJumpInPipedStream(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		jump := format("h264 1280", 6*sec)
		jump.Data = []byte("h264 1280;+4s 6s")
		b := newBench(t, dir, 40*sec, steps(times(3, media(6*sec)), jump, times(3, media(6*sec))))
		b.expect(b.run(), Completed, "", "started")
	})
}

func TestUnavailable(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, 100*sec, []step{failure(0)})
		b.src.repeat = true
		b.expect(b.run(), Failed, "source_unavailable")
		var at []int
		for _, c := range b.src.calls {
			at = append(at, int(c.Sub(b.start)/sec))
		}
		if got := fmt.Sprint(at); got != "[0 1 3 7 15 31 61 91]" {
			t.Errorf("tried at %s", got)
		}
	})
}

// The wait starts over once a run has media again.
func TestBackoffStartsOver(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, 60*sec, steps(failure(0), failure(0), failure(0), // at 0, 1, 3
			boundary(media(6*sec)), media(6*sec), failure(0), // at 7; fails at 19
			reopened(media(6*sec)), times(9, media(6*sec)))) // at 20
		b.run()
		if at := b.src.calls[6].Sub(b.start); at != 20*sec {
			t.Errorf("tried again at %v", at)
		}
		if b.events[0] != "started" {
			t.Errorf("events %v", b.events)
		}
	})
}

// So it does if the runs are too short to show media while they go on.
func TestStreamThatKeepsBreaking(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		var s []step
		for range 20 {
			s = append(s, reopened(media(0)), failure(6*sec)) // stage A starts the run at the next tick
			s[len(s)-2].Data = []byte("h264 1280;5s ")
		}
		b := newBench(t, dir, 60*sec, s)
		b.runner.atEnd = true
		if res := b.run(); res.Duration < 45*sec {
			t.Errorf("only %v", res.Duration)
		}
	})
}

// Scrambled, or a video PID that stays empty.
func TestNoKeyframe(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, 70*sec, []step{{wait: sec, Chunk: source.Chunk{Data: streams.Packets(0, false, 'A')}}})
		b.src.repeat = true
		b.expect(b.run(), Failed, "unsupported_format")
		if b.src.closed != 4 { // two that were given up, and the last one at the end, twice
			t.Errorf("closed %d times", b.src.closed)
		}
	})
}

// Media isn't deleted because of an error that passes.
func TestListUnreadableForAMoment(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, 60*sec, steps(media(5*sec), boundary(media(5*sec)), times(20, media(5*sec))))
		b.runner.atEnd, b.runner.listErrs = true, 2
		b.expect(b.run(), Completed, "", "started")
		if runs, _ := LoadRuns(dir); len(runs) != 2 || len(runs[1].Segments) < 10 {
			t.Errorf("runs %+v", runs)
		}
	})
	bubble(t, func(t *testing.T, dir string) { // nor because of one that stays
		b := newBench(t, dir, 10*sec, steps(media(5*sec), times(20, media(5*sec))))
		b.runner.atEnd, b.runner.listErrs = true, 1000
		b.run()
		if files, _ := filepath.Glob(filepath.Join(dir, "runs/001/seg-*")); len(files) == 0 {
			t.Error("the media is gone")
		}
	})
}

// A network disk that comes back during the recording costs only the time
// it was away.
func TestFolderComesBack(t *testing.T) {
	for _, over := range []bool{false, true} {
		bubble(t, func(t *testing.T, dir string) {
			b := newBench(t, dir, 60*sec, []step{media(6 * sec)})
			b.src.repeat = true
			if over { // there is media, and it only has to be repaired
				b.run()
				b = newBench(t, dir, 0, nil)
				b.job.Source = nil
			}
			runs := filepath.Join(dir, runsDir)
			away := runs + "-away"
			os.Rename(runs, away)
			if err := os.WriteFile(runs, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			c := b.rec.Start(t.Context(), b.job)
			time.Sleep(22 * sec)
			os.Remove(runs)
			os.Rename(away, runs)
			<-c.Done()
			if res := c.Result(); res.Outcome == Failed || res.Duration < 30*sec {
				t.Errorf("over: %v, result %+v", over, res)
			}
		})
	}
}

// A run without a manifest is lost in a restart, so it doesn't count.
func TestManifestCannotBeWritten(t *testing.T) {
	for _, passes := range []bool{true, false} {
		bubble(t, func(t *testing.T, dir string) {
			b := newBench(t, dir, 60*sec, times(20, media(5*sec)))
			c := b.rec.Start(t.Context(), b.job)
			time.Sleep(sec) // the folder is looked at, the run doesn't run yet
			path := filepath.Join(dir, "runs/001/run.json")
			if err := os.MkdirAll(path, 0o755); err != nil {
				t.Fatal(err)
			}
			if passes {
				time.Sleep(20 * sec)
				if s := c.Status(); s.Duration != 0 {
					t.Errorf("claims to have %v", s.Duration)
				}
				os.Remove(path)
			}
			<-c.Done()
			if passes {
				b.expect(c.Result(), Completed, "", "started")
			} else {
				b.expect(c.Result(), Failed, "internal", "started")
			}
		})
	}
}

// What's missing before the start was never asked for.
func TestGapBeforeTheStart(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, 60*sec, steps(media(5*sec), failure(15*sec), reopened(media(5*sec)), times(20, media(5*sec))))
		b.job.Start = b.start.Add(20 * sec)
		res := b.run()
		b.expect(res, Completed, "", "started", "reconnected [after:connection refused]", "gap [seconds:16]")
		if res.Missing != 5*sec { // one at the start, four at the end
			t.Errorf("missing %v", res.Missing)
		}
	})
}

// The first segments come at once, and are older than that.
func TestStartBehindTheLiveEdge(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		s := times(3, media(15*sec))
		for i := range s {
			s[i].wait = 0
		}
		s[0].Behind = 45 * sec // ffmpeg starts three segments back
		b := newBench(t, dir, 30*sec, s)
		res := b.run()
		b.expect(res, Partial, "gaps", "started")
		if res.Missing != 30*sec {
			t.Errorf("missing %v", res.Missing)
		}
	})
}

// The source knows that a reconnect cost nothing.
func TestReconnectWithoutLoss(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, 60*sec, steps(times(4, media(5*sec)), failure(15*sec), times(20, media(5*sec))))
		b.run()
		if runs, _ := LoadRuns(dir); len(runs) != 2 || *runs[1].Gap != 0 {
			t.Errorf("runs %+v", runs)
		}
	})
}

// A run that lasts but brings nothing doesn't make up for a failure.
func TestBackoffWithoutMedia(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		nothing := boundary(format("h264 1280", 0))
		nothing.Data = []byte("h264 1280;")
		b := newBench(t, dir, 100*sec, nil)
		for range 20 {
			b.src.steps = append(b.src.steps, nothing, failure(7*sec))
		}
		b.run()
		if n := len(b.runner.started); n != 6 { // at 0, 8, 17, 28, 43, 66
			t.Errorf("%d tries", n)
		}
	})
}

// The reason of a recording that has media is what's missing.
func TestUnsupportedTail(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, 60*sec, steps(times(3, media(6*sec)), step{err: source.ErrUnsupported}))
		b.expect(b.run(), Partial, "gaps", "started")
	})
}

func TestUnsupported(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, time.Hour, []step{{err: fmt.Errorf("%w: encrypted", source.ErrUnsupported)}})
		b.expect(b.run(), Failed, "unsupported_format")
		if time.Since(b.start) > sec {
			t.Error("kept trying")
		}
	})
	bubble(t, func(t *testing.T, dir string) { // nothing ffmpeg understands
		b := newBench(t, dir, 60*sec, []step{boundary(format("", 6*sec))})
		b.src.repeat = true
		b.expect(b.run(), Failed, "unsupported_format")
	})
	bubble(t, func(t *testing.T, dir string) { // that says more than how the connection ended
		late := boundary(format("", 6*sec))
		b := newBench(t, dir, 7*sec, steps(late, failure(0)))
		b.expect(b.run(), Failed, "unsupported_format")
	})
	bubble(t, func(t *testing.T, dir string) { // ffmpeg doesn't run
		b := newBench(t, dir, 60*sec, []step{boundary(media(6 * sec))})
		b.src.repeat = true
		b.runner.startErr = errors.New("exec format error")
		b.expect(b.run(), Failed, "internal")
	})
}

func TestLateStart(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, 60*sec, steps(media(6*sec), times(9, media(6*sec))))
		b.job.Start = b.start.Add(-time.Minute)
		b.expect(b.run(), Partial, "late_start", "started")
	})
}

func TestDiskFull(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, time.Hour, []step{media(6 * sec)})
		b.src.repeat = true
		b.rec.Free = func(string) (int64, error) {
			if time.Since(b.start) > 25*sec {
				return 5, nil
			}
			return 100, nil
		}
		b.expect(b.run(), Partial, "disk_full", "started")
		if got := time.Since(b.start); got > 31*sec {
			t.Errorf("noticed after %v", got)
		}
		if !strings.HasSuffix(b.playlist(), "#EXT-X-ENDLIST\n") {
			t.Error("the playlist has no end")
		}
	})
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, time.Hour, nil)
		b.free = 5
		b.expect(b.run(), Failed, "disk_full")
		if len(b.src.calls) > 0 {
			t.Error("connected with a full disk")
		}
	})
}

func TestStopAndSetEnd(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, 60*sec, []step{media(6 * sec)})
		b.src.repeat = true
		c := b.rec.Start(t.Context(), b.job)
		time.Sleep(50 * sec)
		if s := c.Status(); s.Duration != 48*sec {
			t.Errorf("status %+v", s)
		}
		c.SetEnd(b.start.Add(120 * sec))
		time.Sleep(50 * sec)
		select {
		case <-c.Done():
			t.Fatal("ended at the old end")
		default:
		}
		c.Stop()
		<-c.Done()
		b.expect(c.Result(), Partial, "stopped_by_user", "started")
		if got := time.Since(b.start); got > 101*sec {
			t.Errorf("stopped after %v", got)
		}
	})
}

// Once it has ended, a later end doesn't change what it came to: whoever
// moved it sees that in the result.
func TestSetEndTooLate(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, 30*sec, []step{media(6 * sec)})
		b.src.repeat, b.runner.slow = true, 3*sec
		c := b.rec.Start(t.Context(), b.job)
		time.Sleep(31 * sec)
		c.SetEnd(b.job.End.Add(time.Hour))
		<-c.Done()
		b.expect(c.Result(), Completed, "", "started")
		if got := c.Result().End; !got.Equal(b.job.End) {
			t.Errorf("end %v", got)
		}
		// Not even between the decision and the cleaning up.
		l := &loop{Recorder: b.rec, ctx: t.Context(), c: &Capture{end: time.Now()}}
		before := l.complete()
		l.c.SetEnd(time.Now().Add(time.Hour))
		if !before || !l.complete() {
			t.Error("it goes on after its end")
		}
	})
}

// After a restart the recorder may be faster than a network disk. One that
// is lost keeps nothing from being recorded.
func TestResumedBeforeTheDisk(t *testing.T) {
	for _, lost := range []bool{false, true} {
		bubble(t, func(t *testing.T, dir string) {
			b := newBench(t, dir, 600*sec, []step{media(6 * sec)})
			b.src.repeat, b.job.Resumed = true, true
			away := dir + "-away"
			if err := os.Rename(dir, away); err != nil {
				t.Fatal(err)
			}
			c := b.rec.Start(t.Context(), b.job)
			time.Sleep(62 * sec)
			if _, err := os.Stat(dir); err == nil {
				t.Error("there's a new folder")
			}
			min, max := 520*sec, 540*sec
			if lost {
				min, max = 280*sec, 300*sec
			} else if err := os.Rename(away, dir); err != nil {
				t.Fatal(err)
			}
			<-c.Done()
			if res := c.Result(); res.Duration < min || res.Duration > max {
				t.Errorf("lost: %v, duration %v", lost, res.Duration)
			}
		})
	}
}

func TestRestart(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, 120*sec, []step{media(6 * sec)})
		b.src.repeat = true
		ctx, cancel := context.WithCancel(t.Context())
		c := b.rec.Start(ctx, b.job)
		time.Sleep(31 * sec)
		cancel()
		<-c.Done()
		if res := c.Result(); !res.Interrupted || res.Outcome != "" || res.Duration != 30*sec {
			t.Errorf("result %+v", res)
		}
		if strings.Contains(b.playlist(), "ENDLIST") {
			t.Error("the playlist says it's over")
		}
		// What a crash leaves behind.
		for _, f := range []string{"001/seg-00005.m4s", "001/ffmpeg.m3u8.tmp", "003/init.mp4"} {
			path := filepath.Join(dir, runsDir, f)
			os.MkdirAll(filepath.Dir(path), 0o755)
			if err := os.WriteFile(path, []byte("half"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(20 * sec)
		again := newBench(t, dir, 0, []step{media(6 * sec)})
		again.src.repeat = true
		again.job.Start, again.job.End = b.job.Start, b.job.End
		res := again.run()
		again.expect(res, Partial, "gaps", "reconnected [after:the recorder was restarted]", "gap [seconds:21]")
		if want := 30*sec + 66*sec; res.Duration != want {
			t.Errorf("duration %v, want %v", res.Duration, want)
		}
		list := again.playlist()
		if !strings.Contains(list, "001/seg-00004.m4s\n#EXT-X-DISCONTINUITY\n#EXT-X-MAP:URI=\"002/init.mp4\"") || strings.Contains(list, "001/seg-00005") || !strings.HasSuffix(list, "ENDLIST\n") {
			t.Errorf("playlist:\n%s", list)
		}
		for _, f := range []string{"001/seg-00005.m4s", "001/ffmpeg.m3u8.tmp", "003"} {
			if _, err := os.Stat(filepath.Join(dir, runsDir, f)); err == nil {
				t.Errorf("%s is still there", f)
			}
		}
	})
}

// The recorder comes back after the window is over.
func TestJudgedAfterRestart(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, 60*sec, steps(times(3, media(6*sec)), boundary(media(6*sec)), times(9, media(6*sec))))
		ctx, cancel := context.WithCancel(t.Context())
		c := b.rec.Start(ctx, b.job)
		time.Sleep(31 * sec)
		cancel()
		<-c.Done()
		// As if it had crashed before the gap was worked out.
		path := filepath.Join(dir, "runs/002/run.json")
		m, _ := os.ReadFile(path)
		os.WriteFile(path, []byte(strings.Replace(string(m), `"gap":0`, `"gap":null`, 1)), 0o644)
		time.Sleep(time.Hour)
		again := newBench(t, dir, 0, nil)
		again.job.Start, again.job.End, again.job.Source = b.job.Start, b.job.End, nil
		again.free = 0 // doesn't matter any more
		res := again.run()
		again.expect(res, Partial, "gaps")
		if res.Duration != 30*sec || len(res.Tracks) != 1 || !strings.HasSuffix(again.playlist(), "ENDLIST\n") {
			t.Errorf("result %+v", res)
		}
		if runs, _ := LoadRuns(dir); len(runs) != 2 || runs[1].Gap == nil {
			t.Errorf("runs %+v", runs)
		}
	})
}

func TestFormatChange(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, 48*sec, steps(times(3, media(6*sec)),
			boundary(format("mpeg2video 720", 6*sec)), format("mpeg2video 720", 6*sec),
			boundary(media(6*sec)), boundary(media(6*sec)), times(9, media(6*sec))))
		res := b.run()
		b.expect(res, Completed, "", "started", "part_started", "part_started")
		if res.ApplePlayable {
			t.Error("MPEG-2 doesn't play on Apple's devices")
		}
		if n := strings.Count(b.playlist(), "#EXT-X-DISCONTINUITY\n"); n != 3 {
			t.Errorf("%d discontinuities", n)
		}
	})
}

// Pieces with a stream's packets but not its format, as ffprobe gives for
// a few packets of LATM sound: the next piece shows the format, so the codec
// didn't change, and nothing is lost.
func TestPiecesTooShortToTell(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, 37*sec, steps(times(3, media(6*sec)), format("h264 ?", 6*sec), media(6*sec),
			times(3, format("h264 ?", 500*time.Millisecond)), media(4500*time.Millisecond)))
		res := b.run()
		b.expect(res, Completed, "", "started")
		if len(b.runner.cutters) != 1 || res.Duration != 36*sec {
			t.Errorf("stage A started %d times; result %+v", len(b.runner.cutters), res)
		}
	})
}

// Two sound tracks that take turns without their formats, as two LATM
// tracks do: neither codec changed.
func TestTracksInDoubtInTurn(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		both := format("h264 1280 aac aac", 6*sec)
		first := format("h264 1280 aac? aac", 500*time.Millisecond)
		second := format("h264 1280 aac aac?", 500*time.Millisecond)
		b := newBench(t, dir, 35*sec, steps(times(3, both), first, second, first, second, first, second, first, second, times(2, both)))
		res := b.run()
		b.expect(res, Completed, "", "started")
		if len(b.runner.cutters) != 1 || res.Duration != 34*sec {
			t.Errorf("stage A started %d times; result %+v", len(b.runner.cutters), res)
		}
	})
}

// A format change right after a piece in doubt: the piece goes to the run
// before the change.
func TestDoubtBeforeAFormatChange(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, 37*sec, steps(times(3, media(6*sec)), format("h264 ?", 6*sec),
			boundary(format("mpeg2video 720", 6*sec)), format("mpeg2video 720", 6*sec), format("mpeg2video 720", 6*sec)))
		res := b.run()
		b.expect(res, Completed, "", "started", "part_started")
		runs, err := LoadRuns(dir)
		if err != nil || len(runs) != 2 || runs[0].Duration() != 24*sec {
			t.Errorf("runs %+v, %v", runs, err)
		}
	})
}

// Pieces in doubt when the recording ends are kept.
func TestPiecesInDoubtAtTheEnd(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, 33*sec, steps(times(5, media(6*sec)), format("h264 ?", sec), times(3, media(6*sec))))
		res := b.run()
		b.expect(res, Completed, "", "started")
		if res.Duration != 31*sec {
			t.Errorf("result %+v", res)
		}
	})
}

// A stream's packets without its format for a while: its codec changed, and
// stage A starts again.
func TestCodecChangesOnTheSameStream(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, 48*sec, steps(times(3, media(6*sec)), times(2, format("h264 ?", 6*sec)), times(3, media(6*sec))))
		b.run()
		if len(b.runner.cutters) != 2 {
			t.Errorf("stage A started %d times", len(b.runner.cutters))
		}
	})
}

// The playlist only grows at its end, also while an old run still finishes.
func TestRunsOverlap(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, 60*sec, steps(times(2, media(6*sec)), boundary(media(2*sec)), times(40, media(2*sec))))
		b.runner.slow = 9 * sec
		c := b.rec.Start(t.Context(), b.job)
		last := ""
		for range 115 {
			time.Sleep(sec / 2)
			got, _ := os.ReadFile(filepath.Join(dir, LiveFile))
			if !strings.HasPrefix(string(got), last) {
				t.Fatalf("after %v:\n%s\nwas:\n%s", time.Since(b.start), got, last)
			}
			last = string(got)
		}
		<-c.Done()
		b.expect(c.Result(), Completed, "", "started")
	})
}

func TestFFmpegCrashes(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, 120*sec, steps(times(4, media(6*sec)), boundary(media(6*sec)), times(40, media(6*sec))))
		c := b.rec.Start(t.Context(), b.job)
		time.Sleep(25 * sec)
		synctest.Wait()
		b.runner.started[0].crash(errors.New("signal: killed"))
		<-c.Done()
		b.expect(c.Result(), Completed, "", "started", "reconnected [after:signal: killed]", "gap [seconds:2]")
		if len(b.runner.started) != 2 {
			t.Errorf("%d processes", len(b.runner.started))
		}
	})
}

// A run that came to nothing doesn't hide what it lost.
func TestEmptyRun(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		nothing := boundary(format("h264 1280", 0))
		nothing.wait, nothing.Data = 20*sec, []byte("h264 1280;")
		b := newBench(t, dir, 90*sec, steps(times(2, media(6*sec)), nothing, boundary(media(6*sec)), times(20, media(6*sec))))
		b.expect(b.run(), Partial, "gaps", "started", "gap [seconds:20]")
		if _, err := os.Stat(filepath.Join(dir, "runs/002")); err == nil {
			t.Error("the empty run is still there")
		}
	})
}

func TestSameFormat(t *testing.T) {
	a := []Track{{Format: Format{Type: "video", Codec: "h264", Width: 1280, Config: "x"}, Language: "deu", Profile: "Main"}, {Format: Format{Type: "audio", Codec: "aac"}}}
	b := []Track{{Format: Format{Type: "video", Codec: "h264", Width: 1280, Config: "x"}, Language: "deu"}, {Format: Format{Type: "audio", Codec: "aac"}}}
	if !SameFormat(a, b) || SameFormat(a, b[:1]) {
		t.Error("the same tracks fit together")
	}
	b[0].Language = "eng"
	if SameFormat(a, b) {
		t.Error("another language doesn't fit")
	}
	b[0].Language, b[0].Config = "deu", "y"
	if SameFormat(a, b) {
		t.Error("another decoder configuration doesn't fit")
	}
}

// After a power cut the manifest can know more than the disk has.
func TestReconcile(t *testing.T) {
	dir := t.TempDir()
	for n := 1; n <= 2; n++ {
		path := filepath.Join(dir, runsDir, runName(n))
		os.MkdirAll(path, 0o755)
		r := Run{Number: n, Dir: path}
		for i := range 3 {
			name := fmt.Sprintf("seg-%05d.m4s", i)
			r.Segments = append(r.Segments, Segment{name, 6, 4})
			os.WriteFile(filepath.Join(path, name), []byte("data"), 0o644)
		}
		os.WriteFile(filepath.Join(path, "init.mp4"), []byte("init"), 0o644)
		if err := r.save(); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(dir, "runs/001", "seg-00001.m4s"), nil, 0o644)
	os.Remove(filepath.Join(dir, "runs/002", "init.mp4"))
	if runs, err := LoadRuns(dir); err != nil || len(runs) != 2 || len(runs[0].Segments) != 3 {
		t.Fatalf("runs %+v, %v", runs, err)
	}
	if runs, err := Reconcile(dir); err != nil || len(runs) != 1 || len(runs[0].Segments) != 1 {
		t.Fatalf("runs %+v, %v", runs, err)
	}
	if runs, _ := LoadRuns(dir); len(runs) != 1 || len(runs[0].Segments) != 1 {
		t.Errorf("the manifests still say %+v", runs)
	}
	left, _ := filepath.Glob(filepath.Join(dir, "runs", "*", "*"))
	if len(left) != 3 {
		t.Errorf("files %v", left)
	}
}

// What is served is what's written.
func TestRunFile(t *testing.T) {
	for _, n := range []int{1, 42, 1234} {
		for _, file := range []string{ffmpeg.InitFile, "seg-00000.m4s", "seg-123456.m4s"} {
			uri := runName(n) + "/" + file
			if got, ok := RunFile(uri); !ok || got != "runs/"+uri {
				t.Errorf("%s: %q %v", uri, got, ok)
			}
		}
	}
	for _, uri := range []string{"", "/", "001", "001/", "001/run.json", "001/ffmpeg.m3u8", "01/init.mp4", "../init.mp4", "001/../init.mp4", "001/x/init.mp4", "001/seg-0.m4s"} {
		if got, ok := RunFile(uri); ok {
			t.Errorf("%q is served as %s", uri, got)
		}
	}
}

func TestPhase(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		b := newBench(t, dir, 60*sec, steps(
			failure(2*sec),         // tried again at 3 s
			times(2, media(6*sec)), // there at 9 and 15 s
			failure(5*sec),         // at 20 s, tried again at 21 s
			reopened(media(6*sec)),
			boundary(format("h264 640", 6*sec)),
			times(20, media(6*sec))))
		c := b.rec.Start(t.Context(), b.job)
		for _, s := range []struct {
			at   time.Duration
			want Phase
		}{{sec, Connecting}, {3 * sec, Interrupted}, {10 * sec, Capturing}, {19 * sec, Capturing}, {22 * sec, Interrupted}, {28 * sec, Capturing}, {34 * sec, Capturing}} {
			time.Sleep(time.Until(b.start.Add(s.at + sec/2)))
			if got := c.Status().Phase; got != s.want {
				t.Errorf("%s after %v, want %s", got, s.at, s.want)
			}
		}
		c.Stop()
		<-c.Done()
	})
}

// An HLS stream goes to stage A through the proxy; when it ends, that's
// the source's doing, and each grant ends with its stage A.
func TestHandedOver(t *testing.T) {
	bubble(t, func(t *testing.T, dir string) {
		list := step{wait: sec, Chunk: source.Chunk{Playlist: []byte("#EXTM3U\n"), Boundary: true, Header: http.Header{"User-Agent": {"channel-ua"}}}}
		b := newBench(t, dir, 10*sec, []step{list})
		b.src.repeat = true
		proxy := &fakeProxy{}
		b.rec.Proxy = proxy
		b.expect(b.run(), Failed, "source_unavailable")
		if len(b.runner.urls) < 2 || proxy.granted != len(b.runner.urls) || proxy.revoked != proxy.granted {
			t.Errorf("%d stage As, %d grants, %d revoked", len(b.runner.urls), proxy.granted, proxy.revoked)
		}
		if s := b.runner.urls[0]; s.URL != egress.PlaylistURL || proxy.header.Get("User-Agent") != "channel-ua" {
			t.Errorf("%+v, %v", s, proxy.header)
		}
	})
}
