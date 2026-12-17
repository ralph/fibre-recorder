package streams

import "time"

// packetSize is the size of an MPEG-TS packet, syncByte its first byte.
const (
	packetSize = 188
	syncByte   = 0x47
)

// Packets is a tiny stand-in for a TS segment, for tests that follow
// segments without decoding them: one packet with a timestamp and null
// packets filled with tag.
func Packets(at time.Duration, audio bool, tag byte) []byte {
	const size, count = packetSize, 8
	b := make([]byte, size*count)
	for i := range b {
		b[i] = tag
	}
	for i := 0; i < len(b); i += size {
		copy(b[i:], []byte{syncByte, 0x1f, 0xff, 0x10}) // null packet
	}
	id := byte(0xe0)
	if audio {
		id = 0xc0
	}
	pts := int64(at*90_000/time.Second) & (1<<33 - 1)
	copy(b, []byte{syncByte, 0x41, 0, 0x10, 0, 0, 1, id, 0, 0, 0x80, 0x80, 5,
		0x21 | byte(pts>>30&7)<<1, byte(pts >> 22), 1 | byte(pts>>15)<<1, byte(pts >> 7), 1 | byte(pts)<<1})
	return b
}

// Tag is the tag of a Packets segment.
func Tag(b []byte) byte {
	if len(b) == 0 {
		return 0
	}
	return b[len(b)-1]
}
