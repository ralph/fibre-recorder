package streams

import (
	"strings"
	"testing"
	"time"

	"fibre-recorder/internal/mediatime"
)

// Every codec the recorder has to deal with can be made (spec §12).
func TestMediaCodecs(t *testing.T) {
	for _, c := range []struct{ video, audio, want string }{
		{"", "", "h264 aac"},
		{"", "ac3", "h264 ac3"},
		{"", "eac3", "h264 eac3"},
		{"", "mp2", "h264 mp2"},
		{"mpeg2video", "mp2", "mpeg2video mp2"},
		{"libx265", "", "hevc aac"},
		{"none", "", "aac"},
	} {
		t.Run(c.want, func(t *testing.T) {
			t.Parallel()
			ts := Media{Video: c.video, Audio: c.audio, Length: 2 * time.Second}.TS(t)
			got := strings.Join(strings.Fields(FFprobe(t, ts, "-show_entries", "stream=codec_name", "-of", "default=nw=1:nk=1")), " ")
			// ffprobe lists the streams once per programme and once overall.
			if !strings.HasPrefix(got, c.want) || len(ts)%mediatime.PacketSize != 0 {
				t.Errorf("%q, %d bytes", got, len(ts))
			}
		})
	}
}

func TestMediaHLS(t *testing.T) {
	for _, fmp4 := range []bool{false, true} {
		segs := Media{FMP4: fmp4, Length: 6 * time.Second}.HLS(t)
		if len(segs) < 3 || segs[0].Duration != 2*time.Second || (segs[0].Init != nil) != fmp4 {
			t.Errorf("fMP4 %v: %d segments", fmp4, len(segs))
		}
	}
}
