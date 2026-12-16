package streams

import (
	"testing"
	"time"

	"fibre-recorder/internal/mpegts"
)

// Packed audio segments (RFC 8216, 3.4): ADTS frames after ID3 tags, one of
// which has the timestamp of the first frame.

// ID3 is an ID3 tag with the timestamp of a packed audio segment, as Apple's
// packagers write it.
func ID3(at time.Duration) []byte { return id3Stamp(int64(at * 90_000 / time.Second)) }

// id3Stamp is the tag with a timestamp at 90 kHz.
func id3Stamp(pts int64) []byte {
	pts &= 1<<33 - 1
	return id3Tag("com.apple.streaming.transportStreamTimestamp",
		[]byte{0, 0, 0, byte(pts >> 32), byte(pts >> 24), byte(pts >> 16), byte(pts >> 8), byte(pts)})
}

// OtherID3 is an ID3 tag with a private frame that isn't the timestamp. Some
// packagers put one in each segment, after the timestamp.
func OtherID3() []byte {
	return id3Tag("com.example.timestamp.utc", []byte("2026-12-16T12:00:00Z"))
}

// id3Tag is an ID3 v2.4 tag with one PRIV frame.
func id3Tag(owner string, data []byte) []byte {
	frame := append(append([]byte(owner), 0), data...)
	tag := append([]byte("PRIV"), syncsafe(len(frame))...)
	tag = append(append(tag, 0, 0), frame...)
	return append(append([]byte{'I', 'D', '3', 4, 0, 0}, syncsafe(len(tag))...), tag...)
}

func syncsafe(n int) []byte {
	return []byte{byte(n >> 21 & 0x7f), byte(n >> 14 & 0x7f), byte(n >> 7 & 0x7f), byte(n & 0x7f)}
}

// ADTS is an ADTS frame of size bytes, AAC LC at 48 kHz in stereo, filled
// with tag. It stands for 1024 samples.
func ADTS(size int, tag byte) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = tag
	}
	copy(b, []byte{0xff, 0xf1, 1<<6 | 3<<2, 2<<6 | byte(size>>11&3), byte(size >> 3), byte(size&7)<<5 | 0x1f, 0xfc})
	return b
}

// PackedAAC is a tiny stand-in for a packed audio segment, for tests that
// follow segments without decoding them: a timestamp, and one frame filled
// with tag.
func PackedAAC(at time.Duration, tag byte) []byte { return append(ID3(at), ADTS(100, tag)...) }

// Pack turns an MPEG-TS segment of AAC audio into a packed audio segment,
// stamped with its first timestamp.
func Pack(t testing.TB, ts []byte) []byte {
	t.Helper()
	pts, es := PES(t, ts)
	if len(pts) == 0 || len(es) == 0 {
		t.Fatal("no audio to pack")
	}
	return append(append(id3Stamp(pts[0]), OtherID3()...), es...)
}

// PES reads the first elementary stream of MPEG-TS: the PTS of each of its
// PES packets, and their content. It fails t when a continuity counter
// jumps, on any PID.
func PES(t testing.TB, ts []byte) (pts []int64, es []byte) {
	t.Helper()
	next := map[int]byte{}
	pid := -1
	for ; len(ts) > 0; ts = ts[mpegts.PacketSize:] {
		if len(ts) < mpegts.PacketSize {
			t.Fatalf("%d bytes left over", len(ts))
		}
		p := mpegts.Packet(ts[:mpegts.PacketSize])
		cc := p[3] & 0x0f
		if want, ok := next[p.PID()]; ok && cc != want && p.PID() != 0x1fff {
			t.Errorf("PID %d: counter %d, want %d", p.PID(), cc, want)
		}
		next[p.PID()] = (cc + 1) & 0x0f
		payload := p.Payload()
		start := p.UnitStart() && len(payload) >= 14 && payload[0] == 0 && payload[1] == 0 && payload[2] == 1
		if pid < 0 && start {
			pid = p.PID()
		}
		if p.PID() != pid {
			continue
		}
		if start {
			if payload[7]&0x80 != 0 {
				pts = append(pts, int64(payload[9]>>1&7)<<30|int64(payload[10])<<22|int64(payload[11]>>1)<<15|int64(payload[12])<<7|int64(payload[13]>>1))
			}
			payload = payload[9+int(payload[8]):]
		}
		es = append(es, payload...)
	}
	return pts, es
}
