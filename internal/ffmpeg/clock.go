package ffmpeg

import (
	"bytes"
	"slices"
	"strconv"
	"sync"
	"time"
)

// Wrap is when the 33-bit clock of MPEG starts over: the clocks of a stream
// and of its subtitles are the same but for multiples of it.
const Wrap = time.Duration((1 << 33) * int64(time.Second) / 90_000)

const (
	// sameClock is how far apart two packets may say the clocks are:
	// rounding.
	sameClock = 20 * time.Millisecond
	// maxTicks bounds what a broken stream can make us keep.
	maxTicks = 1000
)

// Tick is a moment: Out on the time of the pieces, Source on the stream's
// own clock.
type Tick struct{ Out, Source time.Duration }

// Clock relates the pieces' times to the stream's own clock. Each Tick holds
// until the next one: there, the stream's clock jumped.
type Clock []Tick

// Origin is when the media begins, which ffmpeg may put after zero.
func (c Clock) Origin() time.Duration {
	if len(c) == 0 {
		return 0
	}
	return c[0].Out
}

// At is when a moment of the stream's clock is on the pieces' time. After a
// jump, there may be several: the one that counts is the closest to now,
// among those from after on. It's false if there is none (yet).
func (c Clock) At(source, now, after time.Duration) (best time.Duration, ok bool) {
	for i, t := range c {
		at := t.Out + unwrap(source-t.Source)
		if i > 0 && at < t.Out || i+1 < len(c) && at >= c[i+1].Out || at < after {
			continue
		}
		if !ok || (at-now).Abs() < (best-now).Abs() {
			best, ok = at, true
		}
	}
	return best, ok
}

// unwrap returns the shortest way between two moments that are d apart, on a
// clock that starts over.
func unwrap(d time.Duration) time.Duration {
	d %= Wrap
	if d > Wrap/2 {
		return d - Wrap
	}
	if d < -Wrap/2 {
		return d + Wrap
	}
	return d
}

// ticker reads the Ticks out of what ffmpeg logs with -debug_ts. For each
// packet, that has its time as the stream has it, and as ffmpeg goes on with
// it:
//
//	[vist#0:0/h264 @ 0x1] demuxer -> ist_index:0:0 type:video pkt_pts:9000000 pkt_pts_time:100 …
//	[vist#0:0/h264 @ 0x1] demuxer+ffmpeg -> ist_index:0:0 type:video pkt_pts:1920 pkt_pts_time:0.0213333 …
type ticker struct {
	source   time.Duration // of the packet on its way,
	isSource bool          // if it has one

	mu    sync.Mutex
	ticks Clock
}

// line takes a line of the log, and reports whether it's one of -debug_ts's.
func (t *ticker) line(l []byte) bool {
	_, l, ok := bytes.Cut(l, []byte("] "))
	if !ok {
		return false
	}
	before, after := bytes.HasPrefix(l, []byte("demuxer -> ")), bytes.HasPrefix(l, []byte("demuxer+ffmpeg -> "))
	if !before && !after {
		return bytes.HasPrefix(l, []byte("demuxer+tsfixup -> ")) || bytes.HasPrefix(l, []byte("muxer <- "))
	}
	at, ok := ptsTime(l)
	if before {
		t.source, t.isSource = at, ok
	} else if ok && t.isSource {
		t.tick(Tick{Out: at, Source: t.source})
	}
	return true
}

func ptsTime(l []byte) (time.Duration, bool) {
	_, v, ok := bytes.Cut(l, []byte(" pkt_pts_time:"))
	if !ok {
		return 0, false
	}
	v, _, _ = bytes.Cut(v, []byte(" "))
	s, err := strconv.ParseFloat(string(v), 64) // NOPTS isn't a number
	return time.Duration(s * float64(time.Second)), err == nil
}

func (t *ticker) tick(now Tick) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.ticks) == 0 {
		t.ticks = append(t.ticks, now)
		return
	}
	last := &t.ticks[len(t.ticks)-1]
	if unwrap(now.Out-now.Source-last.Out+last.Source).Abs() <= sameClock {
		// Another track may have begun earlier.
		if len(t.ticks) == 1 && now.Out < last.Out {
			*last = now
		}
		return
	}
	if len(t.ticks) == maxTicks {
		t.ticks = slices.Delete(t.ticks, 1, 2)
	}
	t.ticks = append(t.ticks, now)
}

func (t *ticker) get() Clock {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.ticks)
}
