package source

import (
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ralph/fibre-recorder/internal/testutil/streams"
)

// record reads a stream to its end and returns its media and chunks.
func record(t *testing.T, l *Live) (media []byte, chunks []Chunk) {
	t.Helper()
	for {
		c, err := l.Next(t.Context())
		if err == io.EOF {
			return media, chunks
		}
		if err != nil {
			t.Fatal(err)
		}
		media = append(media, c.Data...)
		chunks = append(chunks, c)
	}
}

// wantFrames decodes media and counts its video frames.
func wantFrames(t *testing.T, media []byte, want, slack int) {
	t.Helper()
	if n := streams.Frames(t, media); n < want-slack || n > want+slack {
		t.Errorf("%d frames, want %d", n, want)
	}
}

func TestRecordedTSDecodes(t *testing.T) {
	t.Parallel()
	ts := streams.Media{Length: 6 * time.Second}.TS(t)
	var media []byte
	synctest.Test(t, func(t *testing.T) {
		s := streams.NewServer(t)
		s.Handle("/ch1", &streams.Relay{Data: ts, Join: len(ts) / 3, Chunk: 50_000})
		media, _ = record(t, start(t, options(s, "/ch1")))
	})
	// It joined after about 2 s and decodes from the next keyframe on.
	wantFrames(t, media, 90, 25)
}
