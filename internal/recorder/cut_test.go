package recorder

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/ffmpeg"
)

func TestPickStreams(t *testing.T) {
	video := ffmpeg.Stream{Type: "video", ID: 256, Codec: "h264", Width: 320, Height: 180, Programmes: []int{1}}
	aac := ffmpeg.Stream{Index: 1, Type: "audio", ID: 257, Codec: "aac", SampleRate: 48000, Channels: 2, Programmes: []int{1}}
	silent := ffmpeg.Stream{Index: 2, Type: "audio", ID: 258, Codec: "ac3", Programmes: []int{1}}
	other := ffmpeg.Stream{Index: 3, Type: "video", ID: 300, Codec: "h264", Width: 320, Height: 180, Programmes: []int{2}}
	blind := ffmpeg.Stream{Type: "video", ID: 256, Codec: "h264", Programmes: []int{1}}
	text := ffmpeg.Stream{Index: 4, Type: "subtitle", ID: 259, Codec: "dvb_teletext", Programmes: []int{1}}
	shared := ffmpeg.Stream{Index: 5, Type: "audio", ID: 260, Codec: "aac", SampleRate: 48000, Channels: 2, Programmes: []int{1, 2}}
	for _, c := range []struct {
		name    string
		streams []ffmpeg.Stream
		waited  time.Duration
		now     bool
		ids     []int
		ok      bool
	}{
		{"all there", []ffmpeg.Stream{video, aac, text, other}, 0, false, []int{256, 257}, true},
		{"waits for silence", []ffmpeg.Stream{video, aac, silent}, time.Second, false, nil, false},
		{"goes without it", []ffmpeg.Stream{video, aac, silent}, silentAfter, false, []int{256, 257}, true},
		{"no picture yet", []ffmpeg.Stream{blind, aac}, giveUp, false, nil, false},
		{"not even now", []ffmpeg.Stream{blind, aac}, 0, true, nil, false},
		{"radio", []ffmpeg.Stream{aac, silent}, giveUp, false, []int{257}, true},
		{"radio now", []ffmpeg.Stream{aac, silent}, 0, true, []int{257}, true},
		{"nothing", []ffmpeg.Stream{text}, giveUp, true, nil, false},
		{"shared sound", []ffmpeg.Stream{video, shared, other}, 0, false, []int{256, 260}, true},
	} {
		tracks, _, ok := pickStreams(c.streams, c.waited, c.now)
		var ids []int
		for _, t := range tracks {
			ids = append(ids, t.ID)
		}
		if ok != c.ok || ok && !slices.Equal(ids, c.ids) {
			t.Errorf("%s: %v %v", c.name, ids, ok)
		}
	}
	// What it leaves out is told about.
	if _, left, _ := pickStreams([]ffmpeg.Stream{video, aac, text, other}, 0, false); len(left) != 2 {
		t.Errorf("left out %+v", left)
	}
}

func TestChanged(t *testing.T) {
	type f = map[int]string
	for _, c := range []struct {
		old, now f
		ignored  map[int]bool
		started  bool
		want     bool
	}{
		{f{1: "v", 2: "a"}, f{1: "v", 2: "a"}, nil, true, false},
		{f{1: "v", 2: "a"}, f{1: "v", 2: "a6"}, nil, true, true},
		{f{1: "v", 2: "a"}, f{1: "v", 2: ""}, nil, true, false},  // not in this piece
		{f{1: "v", 2: ""}, f{1: "v", 2: "a"}, nil, false, false}, // the run waits for it
		{f{1: "v", 2: ""}, f{1: "v", 2: "a"}, nil, true, true},   // the run went without it
		{f{1: "v", 2: "a"}, f{1: "v", 2: "m"}, map[int]bool{2: true}, true, false},
		{f{1: "v", 2: "a"}, f{1: "v", 2: "a", 3: "d"}, nil, true, true},
		{f{1: "v", 2: "a"}, f{1: "v", 3: "a"}, nil, true, true},
	} {
		if got := changed(c.old, c.now, c.ignored, c.started); got != c.want {
			t.Errorf("changed(%v, %v, %v, %v) = %v", c.old, c.now, c.ignored, c.started, got)
		}
	}
}

func TestFingerprint(t *testing.T) {
	h264 := ffmpeg.Stream{Type: "video", ID: 256, Codec: "h264", Width: 320, Height: 180, Config: "sps 1"}
	mp2 := ffmpeg.Stream{Type: "audio", ID: 257, Codec: "mp2", SampleRate: 48000, Channels: 2}
	a := fingerprint([]ffmpeg.Stream{h264, mp2})
	h264.Config = "sps 2" // another aspect ratio, say
	if b := fingerprint([]ffmpeg.Stream{h264, mp2}); maps.Equal(a, b) {
		t.Error("another SPS, same fingerprint")
	}
	h264.Config = "sps 1"
	mp2.Channels = 1
	if b := fingerprint([]ffmpeg.Stream{h264, mp2}); maps.Equal(a, b) {
		t.Error("other channels, same fingerprint")
	}
	if b := fingerprint([]ffmpeg.Stream{h264, {Type: "audio", ID: 257}}); b[257] != "" {
		t.Errorf("silent: %v", b)
	}
}

func TestIgnored(t *testing.T) {
	r := &run{
		tracks:  []ffmpeg.Track{{Stream: ffmpeg.Stream{ID: 1}}, {Stream: ffmpeg.Stream{ID: 2}, Convert: true}},
		skipped: []ffmpeg.Skipped{{Stream: ffmpeg.Stream{ID: 3}, Why: ffmpeg.WhySilent}, {Stream: ffmpeg.Stream{ID: 4}, Why: ffmpeg.WhySecond}},
	}
	if got := r.ignored(); !maps.Equal(got, map[int]bool{2: true, 4: true}) {
		t.Errorf("%v", got)
	}
}
