package recorder

import (
	"slices"
	"testing"
	"time"

	"fibre-recorder/internal/ffmpeg"
)

func TestPickStreams(t *testing.T) {
	video := ffmpeg.Stream{Type: "video", ID: 256, Codec: "h264", Width: 320, Programme: 1}
	aac := ffmpeg.Stream{Type: "audio", ID: 257, Codec: "aac", SampleRate: 48000, Channels: 2, Programme: 1}
	silent := ffmpeg.Stream{Type: "audio", ID: 258, Codec: "ac3", Programme: 1}
	other := ffmpeg.Stream{Type: "video", ID: 300, Codec: "h264", Width: 320, Programme: 2}
	blind := ffmpeg.Stream{Type: "video", ID: 256, Codec: "h264", Programme: 1}
	text := ffmpeg.Stream{Type: "subtitle", ID: 259, Codec: "dvb_teletext", Programme: 1}
	for _, c := range []struct {
		name    string
		streams []ffmpeg.Stream
		waited  time.Duration
		now     bool
		ids     []int
		video   bool
		ok      bool
	}{
		{"all there", []ffmpeg.Stream{video, aac, text, other}, 0, false, []int{256, 257}, true, true},
		{"waits for silence", []ffmpeg.Stream{video, aac, silent}, time.Second, false, nil, false, false},
		{"goes without it", []ffmpeg.Stream{video, aac, silent}, silentAfter, false, []int{256, 257}, true, true},
		{"no picture yet", []ffmpeg.Stream{blind, aac}, giveUp, false, nil, false, false},
		{"not even now", []ffmpeg.Stream{blind, aac}, 0, true, nil, false, false},
		{"radio", []ffmpeg.Stream{aac, silent}, giveUp, false, []int{257}, false, true},
		{"radio now", []ffmpeg.Stream{aac, silent}, 0, true, []int{257}, false, true},
		{"nothing", []ffmpeg.Stream{text}, giveUp, true, nil, false, false},
	} {
		ids, video, ok := pickStreams(c.streams, c.waited, c.now)
		if ok != c.ok || ok && (!slices.Equal(ids, c.ids) || video != c.video) {
			t.Errorf("%s: %v %v %v", c.name, ids, video, ok)
		}
	}
}

func TestChanged(t *testing.T) {
	for _, c := range []struct {
		old, now []string
		started  bool
		want     bool
	}{
		{[]string{"v", "a"}, []string{"v", "a"}, true, false},
		{[]string{"v", "a"}, []string{"v", "a6"}, true, true},
		{[]string{"v", "a"}, []string{"v", ""}, true, false},  // not in this piece
		{[]string{"v", ""}, []string{"v", "a"}, false, false}, // what the run waits for
		{[]string{"v", ""}, []string{"v", "a"}, true, true},   // was silent
		{[]string{"v", "-"}, []string{"v", "-"}, true, false}, // converted
		{[]string{"v", "a"}, []string{"v", "a", "d"}, true, true},
	} {
		if got := changed(c.old, c.now, c.started); got != c.want {
			t.Errorf("changed(%q, %q, %v) = %v", c.old, c.now, c.started, got)
		}
	}
	if got := merge([]string{"v", "a"}, []string{"v", ""}); !slices.Equal(got, []string{"v", "a"}) {
		t.Errorf("merge: %q", got)
	}
}

func TestFingerprint(t *testing.T) {
	h264 := ffmpeg.Stream{Type: "video", ID: 256, Codec: "h264", Width: 320, Height: 180, Config: "sps 1"}
	mp2 := ffmpeg.Stream{Type: "audio", ID: 257, Codec: "mp2", SampleRate: 48000, Channels: 2}
	a := fingerprint([]ffmpeg.Stream{h264, mp2}, nil)
	h264.Config = "sps 2" // H.264's PPS go along in the media
	if b := fingerprint([]ffmpeg.Stream{h264, mp2}, nil); !slices.Equal(a, b) {
		t.Errorf("%q, then %q", a, b)
	}
	mp2.Channels = 1
	if b := fingerprint([]ffmpeg.Stream{h264, mp2}, nil); slices.Equal(a, b) {
		t.Error("other channels, same fingerprint")
	}
	// A converted track doesn't count once the run has started.
	r := &run{proc: &fakeProcess{}, tracks: []ffmpeg.Track{{Stream: mp2, Convert: true}}}
	if b := fingerprint([]ffmpeg.Stream{h264, mp2}, r); b[1] != "-" {
		t.Errorf("converted: %q", b)
	}
}
