package ffmpeg

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"fibre-recorder/internal/testutil/streams"
)

// cut runs data through a Cutter, in parts as from a source, and returns
// its folder and pieces once it has ended.
func cut(t *testing.T, tools *Tools, programme int, video bool, data []byte) (string, []Piece) {
	t.Helper()
	dir := t.TempDir()
	c, err := tools.Cut(dir, programme, video)
	if err != nil {
		t.Fatal(err)
	}
	for part := range slices.Chunk(data, 188*50) {
		if err := c.Write(0, part); err != nil {
			t.Fatal(err)
		}
	}
	c.Finish()
	<-c.Done()
	if err := c.Err(); err != nil {
		t.Fatal(err)
	}
	pieces, err := c.Pieces()
	if err != nil {
		t.Fatal(err)
	}
	return dir, pieces
}

func TestCutAtEveryKeyframe(t *testing.T) {
	tools := tools(t)
	// Timestamps start over where the format changes, as when a source
	// switches to another feed.
	a := streams.Media{Length: 3 * time.Second}.TS(t)
	b := streams.Media{Length: 3 * time.Second, Size: "640x360", Channels: 6}.TS(t)
	dir, pieces := cut(t, tools, 0, true, slices.Concat(a, b))

	// A keyframe every second.
	if len(pieces) < 5 || len(pieces) > 7 {
		t.Fatalf("%d pieces: %+v", len(pieces), pieces)
	}
	var formats []string
	for i, p := range pieces {
		if i > 0 && p.Start < pieces[i-1].Start {
			t.Errorf("piece %d starts at %v, before the one before it", i, p.Start)
		}
		media, err := os.ReadFile(filepath.Join(dir, p.Name))
		if err != nil {
			t.Fatal(err)
		}
		// Each piece starts with a keyframe and can be read on its own.
		if first := streams.FFprobe(t, media, "-select_streams", "v", "-show_entries", "packet=flags",
			"-read_intervals", "%+#1", "-of", "csv=p=0"); first[0] != 'K' {
			t.Errorf("piece %d starts with %q", i, first)
		}
		formats = append(formats, streams.Tracks(t, media))
	}
	// The format changes from one piece to the next, never inside one.
	want := []string{"h264 320 aac 2", "h264 640 aac 6"}
	if formats[0] != want[0] || formats[len(formats)-1] != want[1] {
		t.Errorf("formats %q", formats)
	}
	changes := 0
	for i := 1; i < len(formats); i++ {
		if formats[i] != formats[i-1] {
			changes++
		}
	}
	if changes != 1 {
		t.Errorf("%d changes in %q", changes, formats)
	}
}

func TestCutRadio(t *testing.T) {
	tools := tools(t)
	_, pieces := cut(t, tools, 0, false, streams.Media{Length: 5 * time.Second, Video: "none"}.TS(t))
	// About a second each, not one per audio frame.
	if len(pieces) < 4 || len(pieces) > 6 {
		t.Errorf("%d pieces", len(pieces))
	}
}

func TestPiecesAsTheyCome(t *testing.T) {
	tools := tools(t)
	dir := t.TempDir()
	c, err := tools.Cut(dir, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { c.Finish(); <-c.Done() }()
	// More than ffmpeg looks at before it starts (5 s).
	if err := c.Write(0, streams.Media{Length: 10 * time.Second}.TS(t)); err != nil {
		t.Fatal(err)
	}
	// While the stream goes on, every piece but the last is listed.
	deadline := time.Now().Add(10 * time.Second)
	var pieces []Piece
	for len(pieces) < 3 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
		if pieces, err = c.Pieces(); err != nil {
			t.Fatal(err)
		}
	}
	if len(pieces) < 3 {
		t.Fatalf("%d pieces listed", len(pieces))
	}
	for _, p := range pieces {
		if fi, err := os.Stat(filepath.Join(dir, p.Name)); err != nil || fi.Size() == 0 {
			t.Errorf("%s: %v", p.Name, err)
		}
	}
}

func TestParsePiece(t *testing.T) {
	p, err := parsePiece("piece-000001.ts,1.080000,2.080000")
	if err != nil || p != (Piece{"piece-000001.ts", 1080 * time.Millisecond, 2080 * time.Millisecond}) {
		t.Errorf("%+v %v", p, err)
	}
	for _, bad := range []string{"", "a.ts,1", "../a.ts,1,2", "a.ts,x,2"} {
		if _, err := parsePiece(bad); err == nil {
			t.Errorf("%q passed", bad)
		}
	}
}

func TestCutProgramme(t *testing.T) {
	tools := tools(t)
	ts := streams.Media{Length: 3 * time.Second}.TS(t) // ffmpeg calls its programme 1
	if _, pieces := cut(t, tools, 1, true, ts); len(pieces) == 0 {
		t.Error("no pieces of programme 1")
	}
	dir := t.TempDir()
	c, err := tools.Cut(dir, 2, true)
	if err != nil {
		t.Fatal(err)
	}
	c.Write(0, ts)
	c.Finish()
	<-c.Done()
	if c.Err() == nil {
		t.Error("cut a programme that isn't there")
	}
}
