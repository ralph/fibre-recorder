package egress

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// BenchmarkRewrite rewrites a live playlist, as each time ffmpeg loads it
// again: a short one, or one that goes back two hours.
func BenchmarkRewrite(b *testing.B) {
	base, _ := url.Parse("https://cdn.example.invalid/live/ch/index.m3u8?token=0123456789abcdef")
	for _, segments := range []int{6, 1800} {
		var s strings.Builder
		s.WriteString("#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:1000\n#EXT-X-MAP:URI=\"init.mp4\"\n")
		for i := range segments {
			fmt.Fprintf(&s, "#EXT-X-PROGRAM-DATE-TIME:2026-12-13T20:00:%02d.000Z\n#EXTINF:4.000,\nseg_%d.ts?token=0123456789abcdef\n", i%60, i)
		}
		list := []byte(s.String())
		b.Run(fmt.Sprintf("segments=%d", segments), func(b *testing.B) {
			g := newGrant(b.Context(), nil)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := g.rewrite(list, base, masterID); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
