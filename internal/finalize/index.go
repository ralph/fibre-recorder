package finalize

import (
	"fmt"
	"math"
	"strings"
	"time"

	"fibre-recorder/internal/mp4"
)

// Segments in the index are about this long. One fragment more may go in if
// it stays below the maximum.
const (
	segmentLength = 6 * time.Second
	segmentMax    = 9 * time.Second
)

// index is the HLS playlist over parts, with byte ranges into their files.
func index(parts []Part, layouts []mp4.Layout) []byte {
	var body strings.Builder
	longest := time.Duration(0)
	for i, part := range parts {
		if i > 0 {
			body.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		fmt.Fprintf(&body, "#EXT-X-MAP:URI=\"%s\",BYTERANGE=\"%d@0\"\n", part.File, layouts[i].Init)
		for _, s := range segments(layouts[i].Fragments) {
			longest = max(longest, s.Duration)
			fmt.Fprintf(&body, "#EXTINF:%.6f,\n#EXT-X-BYTERANGE:%d@%d\n%s\n", s.Duration.Seconds(), s.Size, s.Offset, part.File)
		}
	}
	return fmt.Appendf(nil, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-INDEPENDENT-SEGMENTS\n%s#EXT-X-ENDLIST\n",
		int(math.Ceil(longest.Seconds())), &body)
}

// segments puts fragments together.
func segments(fragments []mp4.Fragment) (out []mp4.Fragment) {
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

func duration(l mp4.Layout) time.Duration {
	last := l.Fragments[len(l.Fragments)-1]
	return last.Start + last.Duration - l.Fragments[0].Start
}
