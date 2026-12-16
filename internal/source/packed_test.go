package source

import (
	"errors"
	"slices"
	"testing"
	"time"

	"fibre-recorder/internal/hls"
	"fibre-recorder/internal/mpegts"
	"fibre-recorder/internal/testutil/streams"
)

// presented reads what an MPEG-TS stream presents: the PTS of each PES
// packet, the bytes of the audio, and whether each PID's continuity counter
// goes on without a jump.
func presented(t *testing.T, ts []byte) (pts []int64, audio []byte) {
	t.Helper()
	next := map[int]byte{}
	pid := -1 // the audio's
	for ; len(ts) > 0; ts = ts[mpegts.PacketSize:] {
		if len(ts) < mpegts.PacketSize {
			t.Fatalf("%d bytes left over", len(ts))
		}
		p := mpegts.Packet(ts[:mpegts.PacketSize])
		cc := p[3] & 0x0f
		if want, ok := next[p.PID()]; ok && cc != want {
			t.Errorf("PID %d: counter %d, want %d", p.PID(), cc, want)
		}
		next[p.PID()] = (cc + 1) & 0x0f
		payload := p.Payload()
		if pid < 0 && p.UnitStart() && len(payload) > 3 && payload[0] == 0 && payload[1] == 0 && payload[2] == 1 {
			pid = p.PID()
		}
		if p.PID() != pid {
			continue
		}
		if p.UnitStart() {
			h := payload
			pts = append(pts, int64(h[9]>>1&7)<<30|int64(h[10])<<22|int64(h[11]>>1)<<15|int64(h[12])<<7|int64(h[13]>>1))
			payload = payload[9+int(h[8]):]
		}
		audio = append(audio, payload...)
	}
	return pts, audio
}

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
	pts, audio := presented(t, out)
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
	presented(t, slices.Concat(out, out2))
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
	if pts, _ := presented(t, out); !slices.Equal(pts, []int64{wrap - 2000, wrap - 80, 1840}) {
		t.Errorf("PTS %v", pts)
	}
	// Without a tag, the next one goes on after it.
	out, err = k.pack(streams.ADTS(100, 'd'), hls.Segment{Sequence: 2})
	if err != nil {
		t.Fatal(err)
	}
	if pts, _ := presented(t, out); !slices.Equal(pts, []int64{1840 + frameTicks}) {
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
			if pts, _ := presented(t, out); !slices.Equal(pts, []int64{c.want}) {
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
		"with a checksum":             {slices.Concat(streams.ID3(time.Second), checksummed(frame)), []int64{90_000}, 102},
	} {
		var k packer
		out, err := k.pack(c.in, hls.Segment{})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if pts, audio := presented(t, out); !slices.Equal(pts, c.pts) || len(audio) != c.size {
			t.Errorf("%s: PTS %v, %d bytes", name, pts, len(audio))
		}
	}
	var k packer
	if _, err := k.pack(slices.Concat(streams.ID3(time.Second), []byte("<html>")), hls.Segment{}); err == nil || errors.Is(err, ErrUnsupported) {
		t.Errorf("no frames: %v", err)
	}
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
		want, wantAudio := presented(t, s.Data)
		out, err := k.pack(streams.Pack(t, s.Data), hls.Segment{Sequence: int64(i)})
		if err != nil {
			t.Fatal(err)
		}
		got, audio := presented(t, out)
		if len(got) == 0 || got[0] != want[0] || !slices.Equal(audio, wantAudio) {
			t.Errorf("segment %d: PTS %v, want %v; %d bytes, want %d", i, got[:min(3, len(got))], want[:min(3, len(want))], len(audio), len(wantAudio))
		}
	}
}
