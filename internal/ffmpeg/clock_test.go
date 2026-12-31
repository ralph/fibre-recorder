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
	packet("video", 501-wrap.Seconds(), 12.04)
	if c.line([]byte("[hls @ 0x1] Error when loading first segment")) || c.line([]byte("")) {
		t.Error("took a line of the log")
	}
	c.line([]byte("[x] demuxer -> pkt_pts_time:NOPTS "))
	c.line([]byte("[x] demuxer+ffmpeg -> pkt_pts_time:77 "))
	sec := func(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }
	if got, want := c.get(), []Tick{{sec(9.90001), sec(109.9)}, {sec(11.04), sec(500)}}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
