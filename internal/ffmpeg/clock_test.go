package ffmpeg

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestTicker(t *testing.T) {
	var c ticker
	packet := func(kind string, source, out float64) {
		t.Helper()
		for _, l := range []string{
			fmt.Sprintf("[%sst#0:0/x @ 0x1] demuxer -> ist_index:0:0 type:%s pkt_pts:1 pkt_pts_time:%v pkt_dts:1 pkt_dts_time:1 duration:1 duration_time:1", kind, kind, source),
			fmt.Sprintf("[%sst#0:0/x @ 0x1] demuxer+tsfixup -> ist_index:0:0 type:%s pkt_pts:1 pkt_pts_time:%v", kind, kind, out),
			fmt.Sprintf("[%sst#0:0/x @ 0x1] demuxer+ffmpeg -> ist_index:0:0 type:%s pkt_pts:1 pkt_pts_time:%v pkt_dts:1 off:1 off_time:1", kind, kind, out),
			"[segment @ 0x1] muxer <- pts:1 pts_time:1",
		} {
			if !c.line([]byte(l)) {
				t.Errorf("not taken: %s", l)
			}
		}
	}
	packet("video", 110, 10)
	packet("audio", 109.9, 9.90001) // begins earlier; rounded
	packet("video", 111, 11)
	packet("video", 500, 11.04) // a jump that ffmpeg closed
	packet("video", 501-Wrap.Seconds(), 12.04)
	if c.line([]byte("[hls @ 0x1] Error when loading first segment")) || c.line([]byte("")) {
		t.Error("took a line of the log")
	}
	c.line([]byte("[x] demuxer -> pkt_pts_time:NOPTS "))
	c.line([]byte("[x] demuxer+ffmpeg -> pkt_pts_time:77 "))
	sec := func(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }
	if got, want := c.get(), (Clock{{sec(9.90001), sec(109.9)}, {sec(11.04), sec(500)}}); !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestClockAt(t *testing.T) {
	const s = time.Second
	clock := Clock{{Out: 10 * s, Source: 1000 * s}, {Out: 60 * s, Source: 1010 * s}, {Out: 90 * s, Source: 5 * s}}
	for _, c := range []struct {
		name               string
		source, now, after time.Duration
		want               time.Duration // -1: none
	}{
		{"before the start", 995 * s, 30 * s, -10 * s, 5 * s},
		{"in the first stretch", 1005 * s, 30 * s, 0, 15 * s},
		{"of two, the one closest to now", 1020 * s, 75 * s, 0, 70 * s},
		{"the other one", 1020 * s, 25 * s, 0, 30 * s},
		{"not that far back", 1020 * s, 25 * s, 40 * s, 70 * s},
		{"after the last jump", 7 * s, 95 * s, 0, 92 * s},
		{"many clock periods away", 7*s + 10*Wrap, 95 * s, 0, 92 * s},
		{"in no stretch", 3 * s, 95 * s, 0, -1},
	} {
		got, ok := clock.At(c.source, c.now, c.after)
		if !ok {
			got = -1
		}
		if (got - c.want).Abs() > time.Millisecond {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
