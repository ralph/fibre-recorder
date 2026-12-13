// Package boxes builds MP4 boxes for tests.
package boxes

import "encoding/binary"

// Box is a box with a body put together from parts.
func Box(kind string, parts ...[]byte) []byte {
	b := make([]byte, 8)
	copy(b[4:], kind)
	for _, p := range parts {
		b = append(b, p...)
	}
	binary.BigEndian.PutUint32(b, uint32(len(b)))
	return b
}

// U32 is numbers of 32 bits.
func U32(v ...uint32) []byte {
	var b []byte
	for _, n := range v {
		b = binary.BigEndian.AppendUint32(b, n)
	}
	return b
}

// Trak describes a track. handler is "vide" or "soun".
func Trak(id, timescale uint32, handler string) []byte {
	return Box("trak", Box("tkhd", U32(0, 0, 0, id)), Box("mdia", Box("mdhd", U32(0, 0, 0, timescale, 0)), Box("hdlr", U32(0, 0), []byte(handler))))
}
