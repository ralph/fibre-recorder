package ffmpeg

import (
	"bytes"
	"slices"
	"strconv"
	"sync"
	"time"
)

const (
	// wrap is when the 33-bit clock of MPEG starts over.
	wrap = time.Duration((1 << 33) * int64(time.Second) / 90_000)
	// sameClock is how far apart two packets may say the clocks are:
	// rounding.
	sameClock = 20 * time.Millisecond
	// maxTicks bounds what a broken stream can make us keep.
	maxTicks = 1000
)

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
	ticks []Tick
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
	d := (now.Out - now.Source - last.Out + last.Source) % wrap
	if d.Abs() <= sameClock || wrap-d.Abs() <= sameClock {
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

func (t *ticker) get() []Tick {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.ticks)
}
