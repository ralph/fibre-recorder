package recorder

import (
	"fmt"
	"testing"
	"time"
)

// BenchmarkLivePlaylist writes the playlist again, as after each new segment.
func BenchmarkLivePlaylist(b *testing.B) {
	for _, segments := range []int{100, 3600} { // minutes, and about four hours
		r := Run{Number: 1, Manifest: Manifest{StartedAt: time.Date(2026, 12, 13, 20, 0, 0, 0, time.UTC)}}
		for i := range segments {
			r.Segments = append(r.Segments, Segment{Name: fmt.Sprintf("seg-%05d.m4s", i), Duration: 3.84 + float64(i%7)/25})
		}
		b.Run(fmt.Sprintf("segments=%d", segments), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				livePlaylist([]Run{r}, false)
			}
		})
	}
}
