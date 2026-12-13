// Package mp4 reads as much of fragmented MP4 as we need: when fragments
// start, and where they are in a file.
package mp4

import (
	"encoding/binary"
	"math"
	"time"
)

// Find is the body of the first box of a type directly in b, nil without one.
func Find(b []byte, kind string) []byte {
	for body := range Children(b, kind) {
		return body
	}
	return nil
}

// Children yields the bodies of the boxes of a type directly in b. It stops
// at the first box that doesn't fit.
func Children(b []byte, kind string) func(yield func([]byte) bool) {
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

// Track is a track as the init section describes it.
type Track struct {
	ID        uint32
	Timescale uint32 // units per second, never 0
	Video     bool
	duration  uint32 // of a sample, unless the fragment says otherwise
}

// Tracks reads the tracks from the body of a moov box.
func Tracks(moov []byte) map[uint32]Track {
	tracks := map[uint32]Track{}
	for trak := range Children(moov, "trak") {
		mdia := Find(trak, "mdia")
		id, ok1 := afterTimes(Find(trak, "tkhd"))
		scale, ok2 := afterTimes(Find(mdia, "mdhd"))
		hdlr := Find(mdia, "hdlr")
		if ok1 && ok2 && scale > 0 {
			tracks[id] = Track{ID: id, Timescale: scale, Video: len(hdlr) >= 12 && string(hdlr[8:12]) == "vide"}
		}
	}
	for trex := range Children(Find(moov, "mvex"), "trex") {
		if len(trex) < 16 {
			continue
		}
		id := binary.BigEndian.Uint32(trex[4:])
		if tr, ok := tracks[id]; ok {
			tr.duration = binary.BigEndian.Uint32(trex[12:])
			tracks[id] = tr
		}
	}
	return tracks
}

// Time converts units of the track's timescale. It's false for what no real
// media has.
func (t Track) Time(units uint64) (time.Duration, bool) {
	sec, rest := units/uint64(t.Timescale), units%uint64(t.Timescale)
	if sec > math.MaxInt64/uint64(2*time.Second) {
		return 0, false
	}
	return time.Duration(sec)*time.Second + time.Duration(rest)*time.Second/time.Duration(t.Timescale), true
}

// BaseTime reads which track the body of a traf box belongs to and when it
// starts, in the track's units.
func BaseTime(traf []byte) (track uint32, base uint64, ok bool) {
	tfhd, tfdt := Find(traf, "tfhd"), Find(traf, "tfdt")
	if len(tfhd) < 8 || len(tfdt) < 8 {
		return 0, 0, false
	}
	base = uint64(binary.BigEndian.Uint32(tfdt[4:]))
	if tfdt[0] == 1 {
		if len(tfdt) < 12 {
			return 0, 0, false
		}
		base = binary.BigEndian.Uint64(tfdt[4:])
	}
	return binary.BigEndian.Uint32(tfhd[4:]), base, true
}

// length is how long the samples in the body of a traf box last together, in
// the track's units.
func (t Track) length(traf []byte) (sum uint64, ok bool) {
	tfhd := Find(traf, "tfhd")
	if len(tfhd) < 8 {
		return 0, false
	}
	each := t.duration
	const baseOffset, description, duration = 0x1, 0x2, 0x8
	flags, at := binary.BigEndian.Uint32(tfhd), 8
	if flags&baseOffset != 0 {
		at += 8
	}
	if flags&description != 0 {
		at += 4
	}
	if flags&duration != 0 {
		if len(tfhd) < at+4 {
			return 0, false
		}
		each = binary.BigEndian.Uint32(tfhd[at:])
	}
	for trun := range Children(traf, "trun") {
		if len(trun) < 8 {
			return 0, false
		}
		const dataOffset, firstFlags, durations, sizes, sampleFlags, offsets = 0x1, 0x4, 0x100, 0x200, 0x400, 0x800
		flags, count := binary.BigEndian.Uint32(trun), uint64(binary.BigEndian.Uint32(trun[4:]))
		if flags&durations == 0 {
			sum += count * uint64(each)
			continue
		}
		at, size := 8, 0
		for _, f := range []uint32{dataOffset, firstFlags} {
			if flags&f != 0 {
				at += 4
			}
		}
		for _, f := range []uint32{durations, sizes, sampleFlags, offsets} {
			if flags&f != 0 {
				size += 4
			}
		}
		if uint64(len(trun)) < uint64(at)+count*uint64(size) {
			return 0, false
		}
		for range count {
			sum += uint64(binary.BigEndian.Uint32(trun[at:]))
			at += size
		}
	}
	return sum, true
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
