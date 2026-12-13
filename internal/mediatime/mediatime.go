// Package mediatime reads the first media timestamp of an MPEG-TS or fMP4
// segment, so a separate audio rendition can be lined up with the video.
package mediatime

import (
	"encoding/binary"
	"math"
	"time"
)

// PacketSize is the size of an MPEG-TS packet, SyncByte its first byte.
const (
	PacketSize = 188
	SyncByte   = 0x47
)

// Stamp is a media timestamp. Stamps of one stream can be subtracted.
type Stamp struct {
	t     time.Duration
	wraps bool // MPEG-TS: 33 bits at 90 kHz, so it restarts every 26.5 h
}

const tsWrap = (1 << 33) * time.Second / 90_000

// Sub is the time from b to s. For MPEG-TS it's the shorter way around the
// wrap.
func (s Stamp) Sub(b Stamp) time.Duration {
	d := s.t - b.t
	if s.wraps && b.wraps {
		if d > tsWrap/2 {
			d -= tsWrap
		} else if d < -tsWrap/2 {
			d += tsWrap
		}
	}
	return d
}

// First is the first timestamp in data: of its video if it has any, else of
// its first track. data is MPEG-TS packets, or fMP4 fragments for init.
func First(init, data []byte) (Stamp, bool) {
	if len(data) > 0 && data[0] == SyncByte {
		return firstTS(data)
	}
	return firstMP4(init, data)
}

func firstTS(data []byte) (first Stamp, found bool) {
	for ; len(data) >= PacketSize; data = data[PacketSize:] {
		p := data[:PacketSize]
		const hasPayload, hasAdaptation, unitStart = 0x10, 0x20, 0x40
		if p[0] != SyncByte || p[1]&unitStart == 0 || p[3]&hasPayload == 0 {
			continue
		}
		at := 4
		if p[3]&hasAdaptation != 0 {
			at += 1 + int(p[4])
		}
		// PES header: 00 00 01, stream id, length (2), flags (2), header
		// length, then the PTS.
		if at+14 > PacketSize {
			continue
		}
		h := p[at:]
		id := h[3]
		video, audio := id&0xf0 == 0xe0, id&0xe0 == 0xc0 || id == 0xbd // 0xbd: AC-3, E-AC-3
		if h[0] != 0 || h[1] != 0 || h[2] != 1 || !(video || audio) || h[7]&0x80 == 0 {
			continue
		}
		pts := int64(h[9]>>1&7)<<30 | int64(h[10])<<22 | int64(h[11]>>1)<<15 | int64(h[12])<<7 | int64(h[13]>>1)
		s := Stamp{time.Duration(pts) * time.Second / 90_000, true}
		if video {
			return s, true
		}
		if !found {
			first, found = s, true
		}
	}
	return first, found
}

type track struct {
	timescale uint32
	video     bool
}

func firstMP4(init, data []byte) (first Stamp, found bool) {
	tracks := map[uint32]track{}
	for trak := range children(find(init, "moov"), "trak") {
		mdia := find(trak, "mdia")
		id, ok1 := afterTimes(find(trak, "tkhd"))
		scale, ok2 := afterTimes(find(mdia, "mdhd"))
		hdlr := find(mdia, "hdlr")
		if ok1 && ok2 && scale > 0 {
			tracks[id] = track{scale, len(hdlr) >= 12 && string(hdlr[8:12]) == "vide"}
		}
	}
	for traf := range children(find(data, "moof"), "traf") {
		tfhd, tfdt := find(traf, "tfhd"), find(traf, "tfdt")
		if len(tfhd) < 8 || len(tfdt) < 8 {
			continue
		}
		tr, ok := tracks[binary.BigEndian.Uint32(tfhd[4:])]
		if !ok {
			continue
		}
		base := uint64(binary.BigEndian.Uint32(tfdt[4:]))
		if tfdt[0] == 1 {
			if len(tfdt) < 12 {
				continue
			}
			base = binary.BigEndian.Uint64(tfdt[4:])
		}
		sec, rest := base/uint64(tr.timescale), base%uint64(tr.timescale)
		if sec > math.MaxInt64/uint64(2*time.Second) {
			continue
		}
		s := Stamp{t: time.Duration(sec)*time.Second + time.Duration(rest)*time.Second/time.Duration(tr.timescale)}
		if tr.video {
			return s, true
		}
		if !found {
			first, found = s, true
		}
	}
	return first, found
}

// afterTimes reads the 32-bit field after the creation and modification
// times of a tkhd (its track id) or mdhd (its timescale). The times have 32
// bits in version 0 of these boxes and 64 in version 1.
func afterTimes(box []byte) (uint32, bool) {
	if len(box) == 0 {
		return 0, false
	}
	at := 4 + 2*4
	if box[0] == 1 {
		at = 4 + 2*8
	}
	if len(box) < at+4 {
		return 0, false
	}
	return binary.BigEndian.Uint32(box[at:]), true
}

// find is the body of the first box of a type, nil without one.
func find(b []byte, kind string) []byte {
	for body := range children(b, kind) {
		return body
	}
	return nil
}

// children yields the bodies of the boxes of a type directly in b. It stops
// at the first box that doesn't fit.
func children(b []byte, kind string) func(yield func([]byte) bool) {
	return func(yield func([]byte) bool) {
		for len(b) >= 8 {
			size, head := uint64(binary.BigEndian.Uint32(b)), uint64(8)
			switch {
			case size == 1 && len(b) >= 16:
				size, head = binary.BigEndian.Uint64(b[8:]), 16
			case size == 0: // to the end
				size = uint64(len(b))
			}
			if size < head || size > uint64(len(b)) {
				return
			}
			if string(b[4:8]) == kind && !yield(b[head:size]) {
				return
			}
			b = b[size:]
		}
	}
}
