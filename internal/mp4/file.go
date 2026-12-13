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

// Duration is how long the file is.
func (l Layout) Duration() time.Duration {
	last := l.Fragments[len(l.Fragments)-1]
	return last.Start + last.Duration - l.Fragments[0].Start
}

// Read finds the fragments of a file, of which there is at least one. It
// reads only the headers.
func Read(r io.ReaderAt, size int64) (Layout, error) {
	var l Layout
	var lead track
	var moof []byte      // the one whose mdat comes next
	pending := int64(-1) // where the next fragment starts, if it has begun
	err := walk(r, size, func(b box) (err error) {
		switch b.kind {
		case "moov":
			moov, err := b.body()
			if err != nil {
				return err
			}
			l.Init = b.end()
			lead, err = leading(moov)
			return err
		case "moof":
			if l.Init == 0 {
				return errors.New("a fragment comes before the moov box")
			}
			if pending < 0 {
				pending = b.at
			}
			moof, err = b.body()
			l.Samples += samples(moof)
			return err
		case "mdat":
			if moof == nil {
				return errors.New("the file isn't fragmented")
			}
			start, length, ok, err := lead.times(moof)
			moof = nil
			if err != nil {
				return err
			}
			var last *Fragment
			if n := len(l.Fragments); n > 0 {
				last = &l.Fragments[n-1]
			}
			switch {
			case ok:
				if last != nil {
					if last.Duration = start - last.Start; last.Duration <= 0 {
						return fmt.Errorf("the fragment at %d goes back in time", pending)
					}
				}
				l.Fragments = append(l.Fragments, Fragment{pending, b.end() - pending, start, length})
				pending = -1
			case last != nil: // the rest of the sound
				last.Size = b.end() - last.Offset
				pending = -1
			}
		}
		return nil
	})
	if err != nil {
		return Layout{}, err
	}
	if len(l.Fragments) == 0 {
		return Layout{}, errors.New("there are no fragments in the file")
	}
	return l, nil
}

// Samples counts the samples of all tracks in a segment or file.
func Samples(r io.ReaderAt, size int64) (n int64, err error) {
	err = walk(r, size, func(b box) error {
		if b.kind != "moof" {
			return nil
		}
		moof, err := b.body()
		n += samples(moof)
		return err
	})
	return n, err
}

func samples(moof []byte) (n int64) {
	for traf := range children(moof, "traf") {
		for trun := range children(traf, "trun") {
			if len(trun) >= 8 {
				n += int64(binary.BigEndian.Uint32(trun[4:]))
			}
		}
	}
	return n
}

// box is a box at the top level of a file.
type box struct {
	r              io.ReaderAt
	kind           string
	at, head, size int64
}

func (b box) end() int64 { return b.at + b.size }

// maxBody is more than any moov or moof has: an hour of samples.
const maxBody = 64 << 20

// body reads the box, which has to be one with headers.
func (b box) body() ([]byte, error) {
	if b.size-b.head > maxBody {
		return nil, fmt.Errorf("the %s box at %d is too big", b.kind, b.at)
	}
	out := make([]byte, b.size-b.head)
	if _, err := io.ReadFull(io.NewSectionReader(b.r, b.at+b.head, int64(len(out))), out); err != nil {
		return nil, err
	}
	return out, nil
}

// walk visits the boxes of a file, which must all be whole.
func walk(r io.ReaderAt, size int64, visit func(box) error) error {
	for at := int64(0); at < size; {
		var h [16]byte
		n, err := r.ReadAt(h[:min(16, size-at)], at)
		if err != nil && err != io.EOF {
			return err
		}
		kind, head, length, ok := header(h[:n], size-at)
		if !ok {
			return fmt.Errorf("the box at %d is broken or cut short", at)
		}
		b := box{r, kind, at, head, length}
		if err := visit(b); err != nil {
			return err
		}
		at = b.end()
	}
	return nil
}

// leading is the track whose times count: the first video, else the first
// one.
func leading(moov []byte) (best track, err error) {
	for _, t := range tracks(moov) {
		if best.id == 0 || t.video && !best.video || t.video == best.video && t.id < best.id {
			best = t
		}
	}
	if best.id == 0 {
		return best, errors.New("there are no tracks in the file")
	}
	return best, nil
}

// times reads when the track starts in the body of a moof box, and how long
// it goes on. ok is false if the track isn't in there.
func (t track) times(moof []byte) (start, length time.Duration, ok bool, err error) {
	for traf := range children(moof, "traf") {
		id, base, ok := baseTime(traf)
		if !ok {
			return 0, 0, false, errors.New("a fragment doesn't say when it starts")
		}
		if id != t.id {
			continue
		}
		units, ok1 := t.length(traf)
		start, ok2 := t.time(base)
		length, ok3 := t.time(units)
		if !ok1 || !ok2 || !ok3 {
			return 0, 0, false, errors.New("a fragment's times make no sense")
		}
		return start, length, true, nil
	}
	return 0, 0, false, nil
}
