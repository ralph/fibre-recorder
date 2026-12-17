package ffmpeg

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"fibre-recorder/internal/testutil/streams"
)

// av are the PIDs ffmpeg gives the video and audio of what it writes.
var av = []int{256, 257}

// cut runs data through a Cutter, in parts as from a source, and returns
// its folder and pieces once it has ended.
func cut(t *testing.T, tools *Tools, ids []int, video bool, data []byte) (string, []Piece) {
	t.Helper()
	dir := t.TempDir()
	c, err := tools.Cut(dir, ids, video, 0)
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
	dir, pieces := cut(t, tools, av, true, slices.Concat(a, b))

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
	_, pieces := cut(t, tools, []int{256}, false, streams.Media{Length: 5 * time.Second, Video: "none"}.TS(t))
	// About a second each, not one per audio frame.
	if len(pieces) < 4 || len(pieces) > 6 {
		t.Errorf("%d pieces", len(pieces))
	}
}

func TestPiecesAsTheyCome(t *testing.T) {
	tools := tools(t)
	dir := t.TempDir()
	c, err := tools.Cut(dir, av, true, 0)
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

func TestNewStreams(t *testing.T) {
	var n newStreams
	n.Write([]byte("[in#0/mpegts @ 0x1] New subtitle stream with index 3 at pos:1 and DTS:1s\n[in#0/mpegts @ 0x1] New audio str"))
	if n.seen.Load() {
		t.Fatal("a subtitle counted, or half a line")
	}
	n.Write([]byte("eam with index 2 at pos:609872 and DTS:13.394667s\n"))
	if !n.seen.Load() {
		t.Error("the new audio stream wasn't seen")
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

func TestCutSomeStreams(t *testing.T) {
	tools := tools(t)
	ts := streams.Media{Length: 3 * time.Second}.TS(t)
	dir, pieces := cut(t, tools, []int{256}, true, ts)
	if len(pieces) == 0 {
		t.Fatal("no pieces")
	}
	media, err := os.ReadFile(filepath.Join(dir, pieces[0].Name))
	if err != nil {
		t.Fatal(err)
	}
	if got := streams.Tracks(t, media); got != "h264 320" {
		t.Errorf("pieces with %q", got)
	}
	dir = t.TempDir()
	c, err := tools.Cut(dir, []int{999}, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	c.Write(0, ts)
	c.Finish()
	<-c.Done()
	if c.Err() == nil {
		t.Error("cut a stream that isn't there")
	}
}

func TestCutNoticesANewStream(t *testing.T) {
	tools := tools(t)
	gen := func(seconds, offset string, ac3 bool) []byte {
		args := []string{"-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25",
			"-f", "lavfi", "-i", "sine=sample_rate=48000", "-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000",
			"-t", seconds, "-map", "0", "-map", "1"}
		if ac3 {
			args = append(args, "-map", "2", "-c:a:1", "ac3")
		}
		args = append(args, "-c:v", "libx264", "-g", "25", "-pix_fmt", "yuv420p", "-c:a:0", "aac",
			"-output_ts_offset", offset, "-f", "mpegts", "pipe:1")
		out, err := exec.Command("ffmpeg", args...).Output()
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	// The Dolby track comes after the 5 s ffmpeg looks at when it starts.
	ts := slices.Concat(gen("8", "0", false), gen("3", "8", true))
	dir := t.TempDir()
	c, err := tools.Cut(dir, av, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	c.Write(0, ts)
	c.Finish()
	<-c.Done()
	if !c.Grew() {
		t.Error("the new stream wasn't noticed")
	}
}
