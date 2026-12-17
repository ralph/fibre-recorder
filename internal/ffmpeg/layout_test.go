package ffmpeg

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParsePacket(t *testing.T) {
	p, err := parsePacket([]byte("packet|stream_index=1|dts=1024|duration=1024|size=371|pos=5000|flags=K_"))
	if err != nil || p != (packet{stream: 1, dts: 1024, duration: 1024, size: 371, pos: 5000, key: true}) {
		t.Errorf("%+v, %v", p, err)
	}
	for _, bad := range []string{
		"stream|index=0",
		"packet|stream_index=0|dts=N/A|duration=1|size=1|pos=1",
		"packet|stream_index=0|dts=0|duration=1|size=1", // no pos
		"packet|stream_index=0|dts=0|duration=1|size=1|pos=-1",
	} {
		if _, err := parsePacket([]byte(bad)); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

// Fragments as the MP4 reader found them: a fragment starts where the last
// one's samples end, the first one after the init section; samples without
// the lead track are the rest of the last fragment's sound.
func TestBuilder(t *testing.T) {
	b := builder{l: Layout{Init: 100}, pending: 100, chunk: -1, lead: 0,
		timeBase: [][2]int64{{1, 90000}, {1, 48000}}}
	for _, p := range []packet{
		// sound before the first picture, in a fragment of its own
		{stream: 1, dts: 0, duration: 1024, size: 10, pos: 150},
		// fragment 1: moof 150..., samples 200-300
		{stream: 0, dts: 0, duration: 3600, size: 60, pos: 200},
		{stream: 1, dts: 1024, duration: 1024, size: 40, pos: 260},
		// the rest of the sound, after another moof
		{stream: 1, dts: 2048, duration: 1024, size: 50, pos: 350},
		// fragment 2
		{stream: 0, dts: 180000, duration: 3600, size: 100, pos: 500},
	} {
		if err := b.add(p); err != nil {
			t.Fatal(err)
		}
	}
	l, err := b.finish()
	if err != nil {
		t.Fatal(err)
	}
	got := fmt.Sprint(l.Samples, l.End, l.Fragments)
	want := "5 2.04s [{100 300 0s 2s} {400 200 2s 40ms}]"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if err := b.add(packet{stream: 7, pos: 1000}); err == nil {
		t.Error("a packet of an unknown stream")
	}
	if err := b.add(packet{stream: 0, dts: 400000, size: 10, pos: 1000}); err != nil {
		t.Fatal(err)
	}
	if err := b.add(packet{stream: 0, dts: 0, size: 1, pos: 10}); err == nil {
		t.Error("a packet out of order")
	}
}

// Each part of the input has samples, up to its end.
func TestBuilderParts(t *testing.T) {
	two := []packet{
		{stream: 0, dts: 0, duration: 10, size: 50, pos: 50, key: true},   // moof 0-50
		{stream: 0, dts: 10, duration: 10, size: 50, pos: 150, key: true}, // moof 100-150
	}
	for _, c := range []struct {
		name    string
		ends    []int64
		packets []packet
		ok      bool
	}{
		{"whole", []int64{100, 200}, two, true},
		{"cut off", []int64{100, 199}, two, false},
		{"longer", []int64{100, 201}, two, false},
		{"a part without media", []int64{100, 150, 200}, two, false},
		{"one part too many", []int64{100, 200, 300}, two, false},
		{"a part's end without media", []int64{110, 200}, two, false},
		{"damaged", []int64{100, 200}, []packet{two[0], {stream: 0, dts: 10, duration: 10, size: 50, pos: 150, key: true, corrupt: true}}, false},
		{"no keyframe", []int64{100, 200}, []packet{two[0], {stream: 0, dts: 10, duration: 10, size: 50, pos: 150}}, false},
	} {
		b := builder{chunk: -1, leadIsVideo: true, timeBase: [][2]int64{{1, 1000}}, ends: c.ends}
		var err error
		for _, p := range c.packets {
			if err = b.add(p); err != nil {
				break
			}
		}
		if err == nil {
			_, err = b.finish()
		}
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestBuilderBackInTime(t *testing.T) {
	b := builder{chunk: -1, timeBase: [][2]int64{{1, 1000}}}
	for _, p := range []packet{{dts: 1000, duration: 10, size: 10, pos: 0}, {dts: 500, duration: 10, size: 10, pos: 20}} {
		if err := b.add(p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.finish(); err == nil {
		t.Error("a fragment that goes back in time")
	}
}

func TestToTime(t *testing.T) {
	for _, c := range []struct {
		units int64
		tb    [2]int64
		want  time.Duration
	}{
		{90000, [2]int64{1, 90000}, time.Second},
		{1, [2]int64{1, 3}, time.Second / 3},
		{1001, [2]int64{1, 30000}, 33366666 * time.Nanosecond},
		{48000 * 3600 * 8, [2]int64{1, 48000}, 8 * time.Hour},
	} {
		if got, ok := toTime(c.units, c.tb); !ok || got != c.want {
			t.Errorf("%d in %v: %v", c.units, c.tb, got)
		}
	}
	if _, ok := toTime(-1, [2]int64{1, 90000}); ok {
		t.Error("before zero")
	}
}

func box(kind string, size int) []byte {
	b := make([]byte, size)
	binary.BigEndian.PutUint32(b, uint32(size))
	copy(b[4:], kind)
	return b
}

// When we shut down, ffprobe doesn't go on reading.
func TestLayoutStops(t *testing.T) {
	tools := tools(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	path := filepath.Join(t.TempDir(), "a.mp4")
	if err := os.WriteFile(path, append(box("ftyp", 16), box("moov", 16)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := tools.Layout(ctx, path); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	if _, err := tools.Measure(ctx, box("ftyp", 16), []File{{Path: path, Size: 32}}); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
}

func TestMediaEnd(t *testing.T) {
	mfro := box("mfro", 16)
	binary.BigEndian.PutUint32(mfro[12:], 40)
	mfra := append(box("mfra", 24), mfro...)
	binary.BigEndian.PutUint32(mfra, 40)
	file := append(box("mdat", 100), mfra...)
	if end, err := mediaEnd(bytes.NewReader(file), int64(len(file))); end != 100 || err != nil {
		t.Errorf("%d, %v", end, err)
	}
	if end, err := mediaEnd(bytes.NewReader(file[:100]), 100); end != 100 || err != nil {
		t.Errorf("without mfra: %d, %v", end, err)
	}
	binary.BigEndian.PutUint32(file[len(file)-4:], 30)
	if _, err := mediaEnd(bytes.NewReader(file), int64(len(file))); err == nil {
		t.Error("mfro points elsewhere")
	}
}

func TestInitSize(t *testing.T) {
	file := append(append(box("ftyp", 28), box("moov", 1231)...), box("moof", 16)...)
	if n, err := initSize(bytes.NewReader(file)); n != 1259 || err != nil {
		t.Errorf("%d, %v", n, err)
	}
	if _, err := initSize(bytes.NewReader(box("moof", 16))); err == nil {
		t.Error("no ftyp")
	}
	if _, err := initSize(bytes.NewReader(box("ftyp", 28))); err == nil {
		t.Error("no moov")
	}
}
