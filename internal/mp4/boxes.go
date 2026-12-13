// Package mp4 reads as much of fragmented MP4 as we need: when fragments
// start, and where they are in a file.
package mp4

import (
	"encoding/binary"
	"iter"
	"math"
	"math/bits"
	"time"
)

// header reads the header of the box at the start of b. left is how many
// bytes there are from there to the end, which may be more than b has.
func header(b []byte, left int64) (kind string, head, size int64, ok bool) {
	if len(b) < 8 {
		return "", 0, 0, false
	}
	head, size = 8, int64(binary.BigEndian.Uint32(b))
	switch {
	case size == 1 && len(b) >= 16:
		head, size = 16, int64(binary.BigEndian.Uint64(b[8:]))
	case size == 0: // to the end
		size = left
	}
	return string(b[4:8]), head, size, size >= head && size <= left
}

// Whole reports whether b is whole boxes, with the media data after each
// fragment's header.
func Whole(b []byte) bool {
	pending := false
	for len(b) > 0 {
		kind, _, size, ok := header(b, int64(len(b)))
		if !ok {
			return false
		}
		pending = kind == "moof" || pending && kind != "mdat"
		b = b[size:]
	}
	return !pending
}

// Start is when data starts, which is fragments for an init section: the
// video if there is any in it, else its first track.
func Start(init, data []byte) (start time.Duration, found bool) {
	known := tracks(find(init, "moov"))
	for traf := range children(find(data, "moof"), "traf") {
		id, base, ok := baseTime(traf)
		tr, ours := known[id]
		if !ok || !ours {
			continue
		}
		at, ok := tr.time(base)
		if !ok {
			continue
		}
		if tr.video {
			return at, true
		}
		if !found {
			start, found = at, true
		}
	}
	return start, found
}

// find is the body of the first box of a type directly in b, nil without one.
func find(b []byte, kind string) []byte {
	for body := range children(b, kind) {
		return body
	}
	return nil
}

// children yields the bodies of the boxes of a type directly in b. It stops
// at the first box that doesn't fit.
func children(b []byte, kind string) iter.Seq[[]byte] {
	return func(yield func([]byte) bool) {
		for {
			k, head, size, ok := header(b, int64(len(b)))
			if !ok || k == kind && !yield(b[head:size]) {
				return
			}
			b = b[size:]
		}
	}
}

// track is a track as the init section describes it.
type track struct {
	id        uint32
	timescale uint32 // units per second, never 0
	video     bool
	duration  uint32 // of a sample, unless the fragment says otherwise
}

// tracks reads the tracks from the body of a moov box.
func tracks(moov []byte) map[uint32]track {
	out := map[uint32]track{}
	for trak := range children(moov, "trak") {
		mdia := find(trak, "mdia")
		id, ok1 := afterTimes(find(trak, "tkhd"))
		scale, ok2 := afterTimes(find(mdia, "mdhd"))
		hdlr := find(mdia, "hdlr")
		if ok1 && ok2 && scale > 0 {
			out[id] = track{id: id, timescale: scale, video: len(hdlr) >= 12 && string(hdlr[8:12]) == "vide"}
		}
	}
	for trex := range children(find(moov, "mvex"), "trex") {
		if len(trex) < 16 {
			continue
		}
		id := binary.BigEndian.Uint32(trex[4:])
		if tr, ok := out[id]; ok {
			tr.duration = binary.BigEndian.Uint32(trex[12:])
			out[id] = tr
		}
	}
	return out
}

// time converts units of the track's timescale. It's false for what no real
// media has.
func (t track) time(units uint64) (time.Duration, bool) {
	sec, rest := units/uint64(t.timescale), units%uint64(t.timescale)
	if sec > math.MaxInt64/uint64(2*time.Second) {
		return 0, false
	}
	return time.Duration(sec)*time.Second + time.Duration(rest)*time.Second/time.Duration(t.timescale), true
}

// baseTime reads which track the body of a traf box belongs to and when it
// starts, in the track's units.
func baseTime(traf []byte) (track uint32, base uint64, ok bool) {
	tfhd, tfdt := find(traf, "tfhd"), find(traf, "tfdt")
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

// samples counts the samples in the body of a traf box, and how long they
// last together in the track's units.
func (t track) samples(traf []byte) (n int64, sum uint64, ok bool) {
	tfhd := find(traf, "tfhd")
	if len(tfhd) < 8 {
		return 0, 0, false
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
			return 0, 0, false
		}
		each = binary.BigEndian.Uint32(tfhd[at:])
	}
	for trun := range children(traf, "trun") {
		if len(trun) < 8 {
			return 0, 0, false
		}
		const dataOffset, firstFlags, durations, sizes, sampleFlags, offsets = 0x1, 0x4, 0x100, 0x200, 0x400, 0x800
		flags, count := binary.BigEndian.Uint32(trun), uint64(binary.BigEndian.Uint32(trun[4:]))
		n += int64(count)
		if flags&durations == 0 {
			sum += count * uint64(each)
			continue
		}
		at := 8 + 4*bits.OnesCount32(flags&(dataOffset|firstFlags))
		size := 4 * bits.OnesCount32(flags&(durations|sizes|sampleFlags|offsets))
		if uint64(len(trun)) < uint64(at)+count*uint64(size) {
			return 0, 0, false
		}
		for range count {
			sum += uint64(binary.BigEndian.Uint32(trun[at:]))
			at += size
		}
	}
	return n, sum, true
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
