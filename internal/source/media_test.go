package source

import (
	"io"
	"math"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"fibre-recorder/internal/mediatime"
	"fibre-recorder/internal/testutil/streams"
)

// record reads a stream to its end and returns what each track got.
func record(t *testing.T, l *Live) (media [2][]byte, chunks [2][]Chunk) {
	t.Helper()
	for {
		c, err := l.Next(t.Context())
		if err == io.EOF {
			return media, chunks
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(chunks[c.Track]) == 0 {
			media[c.Track] = append(media[c.Track], c.Init...)
		}
		media[c.Track] = append(media[c.Track], c.Data...)
		chunks[c.Track] = append(chunks[c.Track], c)
	}
}

// wantFrames decodes media and counts its video frames.
func wantFrames(t *testing.T, media []byte, want, slack int) {
	t.Helper()
	out := streams.FFprobe(t, media, "-count_frames", "-select_streams", "v:0", "-show_entries", "stream=nb_read_frames", "-of", "csv=p=0")
	fields := strings.FieldsFunc(out, func(r rune) bool { return r < '0' || r > '9' })
	if len(fields) == 0 {
		t.Fatalf("no frames: %q", out)
	}
	if n, _ := strconv.Atoi(fields[0]); math.Abs(float64(n-want)) > float64(slack) {
		t.Errorf("%d frames, want %d", n, want)
	}
}

func TestRecordedTSDecodes(t *testing.T) {
	t.Parallel()
	ts := streams.Media{Length: 6 * time.Second}.TS(t)
	var media [2][]byte
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		s.Handle("/ch1", &streams.Relay{Data: ts, Join: len(ts) / 3, Chunk: 50_000})
		media, _ = record(t, start(t, options(s, "/ch1")))
	})
	// It joined after about 2 s and decodes from the next keyframe on.
	wantFrames(t, media[Main], 90, 25)
}

func TestRecordedHLSDecodes(t *testing.T) {
	t.Parallel()
	for name, p := range map[string]*streams.Playlist{
		"TS":               {Segments: streams.Media{Length: 8 * time.Second}.HLS(t), PerLoad: 1},
		"fMP4":             {Segments: streams.Media{Length: 8 * time.Second, FMP4: true}.HLS(t), PerLoad: 1},
		"byte-range fMP4":  {Segments: streams.Media{Length: 8 * time.Second, FMP4: true}.HLS(t), PerLoad: 1, ByteRange: true},
		"HEVC with E-AC-3": {Segments: streams.Media{Length: 8 * time.Second, FMP4: true, Video: "libx265", Audio: "eac3"}.HLS(t), PerLoad: 1},
	} {
		t.Run(name, func(t *testing.T) {
			var media [2][]byte
			var chunks [2][]Chunk
			synctest.Test(t, func(t *testing.T) {
				s := streams.NewServer(t)
				p.Publish(1)
				s.AddHLS("ch1", p)
				media, chunks = record(t, start(t, options(s, "/ch1.m3u8")))
			})
			wantFrames(t, media[Main], 200, 0)
			for i, c := range chunks[Main] {
				if c.Boundary != (i == 0) {
					t.Errorf("chunk %d: boundary %v", i, c.Boundary)
				}
			}
		})
	}
}

// Separate audio with other segment lengths and sequence numbers than the
// video: its first segment has to cover the start of the first picture.
func TestRecordedSeparateAudioLinesUp(t *testing.T) {
	t.Parallel()
	for name, fmp4 := range map[string]bool{"TS": false, "fMP4": true} {
		t.Run(name, func(t *testing.T) {
			v := &streams.Playlist{Segments: streams.Media{Length: 20 * time.Second, Audio: "none", FMP4: fmp4}.HLS(t), First: 4000, PerLoad: 1}
			a := &streams.Playlist{Segments: streams.Media{Length: 20 * time.Second, Video: "none", FMP4: fmp4, Segment: 3 * time.Second}.HLS(t), First: 12, PerLoad: 1}
			v.Publish(7) // starts with the fifth segment, at 8 s
			a.Publish(4)
			var media [2][]byte
			var chunks [2][]Chunk
			synctest.Test(t, func(t *testing.T) {
				s := streams.NewServer(t)
				master(s, v, a)
				media, chunks = record(t, start(t, options(s, "/ch1.m3u8")))
			})
			wantFrames(t, media[Main], 300, 0)
			first := func(track Track) mediatime.Stamp {
				c := chunks[track][0]
				s, ok := mediatime.First(c.Init, c.Data)
				if !ok {
					t.Fatal("no timestamp")
				}
				return s
			}
			if lead := first(Main).Sub(first(Audio)); lead < -slack || lead > 3*time.Second {
				t.Errorf("the audio starts %v before the video", lead)
			}
			var length time.Duration
			for _, c := range chunks[Audio] {
				length += c.Duration
			}
			if length < 12*time.Second-slack {
				t.Errorf("%v of audio for 12 s of video", length)
			}
		})
	}
}
