package mp4

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"
)

// Layout is where things are in a fragmented MP4 file.
type Layout struct {
	// Init is the size of the init section (ftyp and moov), which is at the
	// start of the file.
	Init      int64
	Fragments []Fragment
	Samples   int64 // in all tracks: pictures and audio frames
}

// Fragment is a piece of a file that can be decoded on its own, given the
// init section.
type Fragment struct {
	Offset, Size    int64
	Start, Duration time.Duration // of the video, or the first track without one
}

// maxHeader is more than any moov or moof has: an hour of samples.
const maxHeader = 64 << 20

// Read finds the fragments of a file. It reads only the headers, so it's
// quick for large files, too.
func Read(r io.ReaderAt, size int64) (Layout, error) {
	var l Layout
	var track Track
	var length time.Duration // of the last fragment
	var moof []byte          // the one whose mdat comes next
	pending := int64(-1)     // where the next fragment starts, if it has begun
	for at := int64(0); at < size; {
		kind, head, n, err := boxAt(r, at, size)
		if err != nil {
			return Layout{}, err
		}
		switch kind {
		case "moov":
			b, err := body(r, kind, at+head, n-head)
			if err != nil {
				return Layout{}, err
			}
			if track, err = leading(b); err != nil {
				return Layout{}, err
			}
			l.Init = at + n
		case "moof":
			if l.Init == 0 {
				return Layout{}, errors.New("a fragment comes before the moov box")
			}
			if moof, err = body(r, kind, at+head, n-head); err != nil {
				return Layout{}, err
			}
			if pending < 0 {
				pending = at
			}
			l.Samples += samples(moof)
		case "mdat":
			if moof == nil {
				return Layout{}, errors.New("the file isn't fragmented")
			}
			start, d, ok, err := track.times(moof)
			moof = nil
			if err != nil {
				return Layout{}, err
			}
			end := at + n
			last := len(l.Fragments) - 1
			switch {
			case ok:
				if last >= 0 {
					f := &l.Fragments[last]
					if f.Duration = start - f.Start; f.Duration <= 0 {
						return Layout{}, fmt.Errorf("the fragment at %d goes back in time", pending)
					}
				}
				l.Fragments = append(l.Fragments, Fragment{Offset: pending, Size: end - pending, Start: start})
				length, pending = d, -1
			case last >= 0: // the rest of the sound
				l.Fragments[last].Size = end - l.Fragments[last].Offset
				pending = -1
			}
		}
		at += n
	}
	if len(l.Fragments) == 0 {
		return Layout{}, errors.New("there are no fragments in the file")
	}
	l.Fragments[len(l.Fragments)-1].Duration = length
	return l, nil
}

// Samples counts the samples of all tracks in a segment or file.
func Samples(r io.ReaderAt, size int64) (n int64, err error) {
	for at := int64(0); at < size; {
		kind, head, length, err := boxAt(r, at, size)
		if err != nil {
			return 0, err
		}
		if kind == "moof" {
			b, err := body(r, kind, at+head, length-head)
			if err != nil {
				return 0, err
			}
			n += samples(b)
		}
		at += length
	}
	return n, nil
}

func samples(moof []byte) (n int64) {
	for traf := range Children(moof, "traf") {
		for trun := range Children(traf, "trun") {
			if len(trun) >= 8 {
				n += int64(binary.BigEndian.Uint32(trun[4:]))
			}
		}
	}
	return n
}

// body reads a header box.
func body(r io.ReaderAt, kind string, at, size int64) ([]byte, error) {
	if size > maxHeader {
		return nil, fmt.Errorf("the %s box at %d is too big", kind, at)
	}
	b := make([]byte, size)
	_, err := r.ReadAt(b, at)
	if err == io.EOF { // it ends where the file does
		err = nil
	}
	return b, err
}

// boxAt reads the header of the box at an offset.
func boxAt(r io.ReaderAt, at, end int64) (kind string, head, size int64, err error) {
	var h [16]byte
	if end-at < 8 {
		return "", 0, 0, fmt.Errorf("there is half a box at %d", at)
	}
	if _, err := r.ReadAt(h[:8], at); err != nil {
		return "", 0, 0, err
	}
	head, size = 8, int64(binary.BigEndian.Uint32(h[:]))
	switch size {
	case 0: // to the end
		size = end - at
	case 1:
		if end-at < 16 {
			return "", 0, 0, fmt.Errorf("there is half a box at %d", at)
		}
		if _, err := r.ReadAt(h[8:], at+8); err != nil {
			return "", 0, 0, err
		}
		head, size = 16, int64(binary.BigEndian.Uint64(h[8:]))
	}
	if size < head || size > end-at {
		return "", 0, 0, fmt.Errorf("the box at %d has a wrong size", at)
	}
	return string(h[4:8]), head, size, nil
}

// leading is the track whose times count: the first video, else the first
// one.
func leading(moov []byte) (best Track, err error) {
	for _, t := range Tracks(moov) {
		if best.ID == 0 || t.Video && !best.Video || t.Video == best.Video && t.ID < best.ID {
			best = t
		}
	}
	if best.ID == 0 {
		return best, errors.New("there are no tracks in the file")
	}
	return best, nil
}

// times reads when the track starts in the body of a moof box, and how long
// it goes on. ok is false if the track isn't in there.
func (t Track) times(moof []byte) (start, length time.Duration, ok bool, err error) {
	for traf := range Children(moof, "traf") {
		id, base, ok := BaseTime(traf)
		if !ok {
			return 0, 0, false, errors.New("a fragment doesn't say when it starts")
		}
		if id != t.ID {
			continue
		}
		units, ok1 := t.length(traf)
		start, ok2 := t.Time(base)
		length, ok3 := t.Time(units)
		if !ok1 || !ok2 || !ok3 {
			return 0, 0, false, errors.New("a fragment's times make no sense")
		}
		return start, length, true, nil
	}
	return 0, 0, false, nil
}
