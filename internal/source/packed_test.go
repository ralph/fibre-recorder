package source

import (
	"errors"
	"slices"
	"testing"
	"time"

	"fibre-recorder/internal/hls"
	"fibre-recorder/internal/testutil/streams"
)

const frameTicks = 1920 // 1024 samples at 48 kHz, in 90 kHz ticks

func TestPackedAAC(t *testing.T) {
	t.Parallel()
	frames := slices.Concat(streams.ADTS(100, 'a'), streams.ADTS(400, 'b'), streams.ADTS(9, 'c'))
	in := slices.Concat(streams.ID3(10*time.Second), streams.OtherID3(), frames)
	if !packedAAC(in) || !packedAAC(frames) || packedAAC(streams.Packets(0, true, 'a')) {
		t.Error("not told apart")
	}
	var k packer
	out, err := k.pack(in, hls.Segment{Sequence: 5})
	if err != nil {
		t.Fatal(err)
	}
	pts, audio := streams.PES(t, out)
	if want := []int64{900_000, 900_000 + frameTicks, 900_000 + 2*frameTicks}; !slices.Equal(pts, want) {
		t.Errorf("PTS %v, want %v", pts, want)
	}
	if !slices.Equal(audio, frames) {
		t.Error("the frames changed")
	}
	if Tag := streams.Tag(out); Tag != 'c' {
		t.Errorf("ends with %q", Tag)
	}
	// The next segment goes on with the counters: one stream.
	out2, err := k.pack(slices.Concat(streams.ID3(11*time.Second), streams.ADTS(300, 'd')), hls.Segment{Sequence: 6})
	if err != nil {
		t.Fatal(err)
	}
	streams.PES(t, slices.Concat(out, out2))
}

// The timestamps have 33 bits and restart every 26.5 hours, in the middle
// of a segment too.
func TestPackedAACRollsOver(t *testing.T) {
	t.Parallel()
	const wrap = 1 << 33
	var k packer
	out, err := k.pack(slices.Concat(streams.ID3(time.Duration(wrap-2000)*time.Second/90_000+time.Microsecond),
		streams.ADTS(100, 'a'), streams.ADTS(100, 'b'), streams.ADTS(100, 'c')), hls.Segment{Sequence: 1})
	if err != nil {
		t.Fatal(err)
	}
	if pts, _ := streams.PES(t, out); !slices.Equal(pts, []int64{wrap - 2000, wrap - 80, 1840}) {
		t.Errorf("PTS %v", pts)
	}
	// Without a tag, the next one goes on after it.
	out, err = k.pack(streams.ADTS(100, 'd'), hls.Segment{Sequence: 2})
	if err != nil {
		t.Fatal(err)
	}
	if pts, _ := streams.PES(t, out); !slices.Equal(pts, []int64{1840 + frameTicks}) {
		t.Errorf("PTS %v", pts)
	}
}

// A segment without a timestamp goes on from the segment just before it,
// and can't be placed after anything else.
func TestPackedAACWithoutTimestamp(t *testing.T) {
	t.Parallel()
	tagged := slices.Concat(streams.ID3(time.Second), streams.ADTS(100, 'a'))
	bare := streams.ADTS(100, 'b')
	for name, c := range map[string]struct {
		before *hls.Segment // tagged, if not nil
		seg    hls.Segment
		want   int64 // the PTS, or 0 if it's refused
	}{
		"the first":             {nil, hls.Segment{Sequence: 2}, 0},
		"after the one before":  {&hls.Segment{Sequence: 1}, hls.Segment{Sequence: 2}, 90_000 + frameTicks},
		"after a hole":          {&hls.Segment{Sequence: 1}, hls.Segment{Sequence: 3}, 0},
		"after a discontinuity": {&hls.Segment{Sequence: 1}, hls.Segment{Sequence: 2, Discontinuity: true}, 0},
		"after one renumbered":  {&hls.Segment{Sequence: 9}, hls.Segment{Sequence: 2}, 0},
	} {
		var k packer
		if c.before != nil {
			if _, err := k.pack(tagged, *c.before); err != nil {
				t.Fatal(err)
			}
		}
		out, err := k.pack(bare, c.seg)
		switch {
		case c.want == 0 && !errors.Is(err, ErrUnsupported):
			t.Errorf("%s: %v", name, err)
		case c.want == 0:
		case err != nil:
			t.Errorf("%s: %v", name, err)
		default:
			if pts, _ := streams.PES(t, out); !slices.Equal(pts, []int64{c.want}) {
				t.Errorf("%s: PTS %v", name, pts)
			}
		}
	}
}

func TestPackedAACOddities(t *testing.T) {
	t.Parallel()
	frame := streams.ADTS(100, 'a')
	// v2.3 counts frame sizes in plain bytes: 200 isn't a syncsafe number.
	v23 := []byte{'I', 'D', '3', 3, 0, 0, 0, 0, 2, 17, 'P', 'R', 'I', 'V', 0, 0, 0, 200, 0, 0}
	v23 = append(v23, make([]byte, 200)...)
	v23 = append(v23, 'P', 'R', 'I', 'V', 0, 0, 0, 53, 0, 0)
	v23 = append(append(v23, "com.apple.streaming.transportStreamTimestamp\x00"...), 0, 0, 0, 0, 0, 0, 0x23, 0x28)
	for name, c := range map[string]struct {
		in   []byte
		pts  []int64
		size int // of the audio
	}{
		"ID3 v2.3":                    {slices.Concat(v23, frame), []int64{9000}, 100},
		"timestamp in the second tag": {slices.Concat(streams.OtherID3(), streams.ID3(time.Second), frame), []int64{90_000}, 100},
		"a tag between frames":        {slices.Concat(streams.ID3(time.Second), frame, streams.OtherID3(), frame), []int64{90_000, 90_000 + frameTicks}, 200},
		"cut short":                   {slices.Concat(streams.ID3(time.Second), frame, frame[:50]), []int64{90_000}, 100},
		// 48 kHz, then 24 kHz: the second frame lasts twice as long.
		"the rate changes": {slices.Concat(streams.ID3(time.Second), frame, frame24k(frame), frame24k(frame), frame), []int64{90_000, 90_000 + frameTicks, 90_000 + 3*frameTicks, 90_000 + 5*frameTicks}, 400},
		"with a checksum":  {slices.Concat(streams.ID3(time.Second), checksummed(frame)), []int64{90_000}, 102},
	} {
		var k packer
		out, err := k.pack(c.in, hls.Segment{})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if pts, audio := streams.PES(t, out); !slices.Equal(pts, c.pts) || len(audio) != c.size {
			t.Errorf("%s: PTS %v, %d bytes", name, pts, len(audio))
		}
	}
	var k packer
	if _, err := k.pack(slices.Concat(streams.ID3(time.Second), []byte("<html>")), hls.Segment{}); err == nil || errors.Is(err, ErrUnsupported) {
		t.Errorf("no frames: %v", err)
	}
}

// frame24k is an ADTS frame at 24 kHz.
func frame24k(frame []byte) []byte {
	b := slices.Clone(frame)
	b[2] = b[2]&^0x3c | 6<<2
	return b
}

// checksummed is an ADTS frame with a CRC after its header.
func checksummed(frame []byte) []byte {
	b := slices.Concat(frame[:7], []byte{0, 0}, frame[7:])
	n := len(b)
	b[1] &^= 1
	b[3], b[4], b[5] = b[3]&^3|byte(n>>11&3), byte(n>>3), byte(n&7)<<5|0x1f
	return b
}

// Real AAC, packed and packed again, presents the same as the MPEG-TS it
// came from.
func TestPackedAACFromFFmpeg(t *testing.T) {
	t.Parallel()
	segs := streams.Media{Length: 4 * time.Second, Video: "none"}.HLS(t)
	var k packer
	for i, s := range segs {
		want, wantAudio := streams.PES(t, s.Data)
		out, err := k.pack(streams.Pack(t, s.Data), hls.Segment{Sequence: int64(i)})
		if err != nil {
			t.Fatal(err)
		}
		got, audio := streams.PES(t, out)
		if len(got) == 0 || got[0] != want[0] || !slices.Equal(audio, wantAudio) {
			t.Errorf("segment %d: PTS %v, want %v; %d bytes, want %d", i, got[:min(3, len(got))], want[:min(3, len(want))], len(audio), len(wantAudio))
		}
	}
}

// priv is an ID3 v2.4 tag with one PRIV frame of raw content, with the tag's
// and the frame's format flags.
func priv(tagFlags, format byte, content []byte) []byte {
	n := len(content)
	frame := append([]byte{'P', 'R', 'I', 'V', byte(n >> 21 & 0x7f), byte(n >> 14 & 0x7f), byte(n >> 7 & 0x7f), byte(n & 0x7f), 0, format}, content...)
	n = len(frame)
	return append([]byte{'I', 'D', '3', 4, 0, tagFlags, byte(n >> 21 & 0x7f), byte(n >> 14 & 0x7f), byte(n >> 7 & 0x7f), byte(n & 0x7f)}, frame...)
}

func TestPackedAACTagFlags(t *testing.T) {
	t.Parallel()
	owner := []byte("com.apple.streaming.transportStreamTimestamp\x00")
	// 0x1_ffe1_0000: its bytes ff e1 get a 0 between them when unsynchronised.
	const pts = 0x1_ffe1_0000
	stamp := []byte{0, 0, 0, 1, 0xff, 0xe1, 0, 0}
	stuffed := []byte{0, 0, 0, 1, 0xff, 0, 0xe1, 0, 0}
	frame := streams.ADTS(100, 'a')
	for name, c := range map[string]struct {
		tag  []byte
		want int64 // 0: no timestamp
	}{
		"unsynchronised frame": {priv(0, 0x02, slices.Concat(owner, stuffed)), pts},
		"unsynchronised tag":   {priv(0x80, 0, slices.Concat(owner, stuffed)), pts},
		"group and length":     {priv(0, 0x41, slices.Concat([]byte{7, 0, 0, 0, 53}, owner, stamp)), pts},
		"compressed":           {priv(0, 0x08, slices.Concat(owner, stamp)), 0},
		"reserved bits set":    {priv(0, 0, slices.Concat(owner, []byte{0, 0, 0, 3, 0, 0, 0, 0})), 0},
	} {
		got, found, rest := id3(slices.Concat(c.tag, frame))
		if found != (c.want != 0) || found && got != c.want || len(rest) != len(frame) {
			t.Errorf("%s: %#x, %v, %d bytes left", name, got, found, len(rest))
		}
	}
}

// A segment that was cut short is tried again; one that ends early tells
// nothing about where the next one starts.
func TestPackedAACCutShort(t *testing.T) {
	t.Parallel()
	frame := streams.ADTS(100, 'a')
	cut := slices.Concat(streams.ID3(time.Second), frame[:50])
	if !packedAAC(cut) {
		t.Fatal("not taken for packed AAC")
	}
	var k packer
	if _, err := k.pack(cut, hls.Segment{Sequence: 1}); err == nil || errors.Is(err, ErrUnsupported) {
		t.Errorf("cut in the first frame: %v", err)
	}
	if _, err := k.pack(slices.Concat(streams.ID3(time.Second), frame, frame[:50]), hls.Segment{Sequence: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := k.pack(frame, hls.Segment{Sequence: 2}); !errors.Is(err, ErrUnsupported) {
		t.Errorf("after a cut segment: %v", err)
	}
}

// ffmpeg can't copy ADTS frames with a checksum and several blocks.
func TestPackedAACSeveralBlocksWithChecksum(t *testing.T) {
	t.Parallel()
	frame := checksummed(streams.ADTS(100, 'a'))
	frame[6] |= 1 // two blocks
	var k packer
	if _, err := k.pack(slices.Concat(streams.ID3(time.Second), frame), hls.Segment{}); !errors.Is(err, ErrUnsupported) {
		t.Errorf("%v", err)
	}
}
