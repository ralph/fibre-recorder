package finalize

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/ralph/fibre-recorder/internal/ffmpeg"
)

// Segments in the index are about this long. One fragment more may go in if
// it stays below the maximum.
const (
	segmentLength = 6 * time.Second
	segmentMax    = 9 * time.Second
)

// index is the HLS playlist over parts, with byte ranges into their files.
func index(parts []joined) []byte {
	return playlist("#EXT-X-INDEPENDENT-SEGMENTS\n", parts, func(b *strings.Builder, p joined) (longest time.Duration) {
		fmt.Fprintf(b, "#EXT-X-MAP:URI=\"%s\",BYTERANGE=\"%d@0\"\n", p.File, p.layout.Init)
		for _, s := range segments(p.layout.Fragments) {
			longest = max(longest, s.Duration)
			fmt.Fprintf(b, "#EXTINF:%.6f,\n#EXT-X-BYTERANGE:%d@%d\n%s\n", s.Duration.Seconds(), s.Size, s.Offset, p.File)
		}
		return longest
	})
}

// playlist is an HLS playlist over parts. write adds the segments of one, and
// returns the longest.
func playlist(tags string, parts []joined, write func(b *strings.Builder, p joined) time.Duration) []byte {
	var body strings.Builder
	longest := time.Duration(0)
	for i, p := range parts {
		if i > 0 {
			body.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		longest = max(longest, write(&body, p))
	}
	return fmt.Appendf(nil, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n%s%s#EXT-X-ENDLIST\n",
		int(math.Ceil(longest.Seconds())), tags, &body)
}

// segments puts fragments together.
func segments(fragments []ffmpeg.Fragment) (out []ffmpeg.Fragment) {
	for i, f := range fragments {
		if i > 0 {
			s := &out[len(out)-1]
			if s.Duration < segmentLength && s.Duration+f.Duration <= segmentMax {
				s.Size = f.Offset + f.Size - s.Offset
				s.Duration += f.Duration
				continue
			}
		}
		out = append(out, f)
	}
	return out
}
