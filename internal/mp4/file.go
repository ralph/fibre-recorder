package mp4

import (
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
	Media
}

// Media is what fragments have in all tracks together.
type Media struct {
	Samples int64         // pictures and audio frames
	End     time.Duration // of the last one
}

// Add counts in the fragments of other, which belong to the same tracks.
func (m *Media) Add(other Media) {
	m.Samples += other.Samples
	m.End = max(m.End, other.End)
}

// Fragment is a piece of a file that can be decoded on its own, given the
// init section.
type Fragment struct {
	Offset, Size    int64
	Start, Duration time.Duration // of the video, or the first track without one; the last one goes on to the end
}

// Duration is how long the file is.
func (l Layout) Duration() time.Duration { return l.End - l.Fragments[0].Start }

// Read finds the fragments of a file, of which there is at least one. It
// reads only the headers.
func Read(r io.ReaderAt, size int64) (Layout, error) {
	var l Layout
	var known map[uint32]track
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
			known = tracks(moov)
			lead, err = leading(known)
			return err
		case "moof":
			if l.Init == 0 {
				return errors.New("a fragment comes before the moov box")
			}
			if pending < 0 {
				pending = b.at
			}
			if moof, err = b.body(); err != nil {
				return err
			}
			m, err := measure(known, moof)
			l.Add(m)
			return err
		case "mdat":
			if moof == nil {
				return errors.New("the file isn't fragmented")
			}
			start, ok := lead.start(moof)
			moof = nil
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
				l.Fragments = append(l.Fragments, Fragment{Offset: pending, Size: b.end() - pending, Start: start})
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
	last := &l.Fragments[len(l.Fragments)-1]
	if last.Duration = l.End - last.Start; last.Duration <= 0 {
		return Layout{}, errors.New("there is nothing in the last fragment")
	}
	return l, nil
}

// Measure looks at a segment of a run. init is the run's init section. A
// segment without any media is an error.
func Measure(init []byte, r io.ReaderAt, size int64) (m Media, err error) {
	known := tracks(find(init, "moov"))
	err = walk(r, size, func(b box) error {
		if b.kind != "moof" {
			return nil
		}
		moof, err := b.body()
		if err != nil {
			return err
		}
		more, err := measure(known, moof)
		m.Add(more)
		return err
	})
	if err == nil && m.Samples == 0 {
		err = errors.New("there is no media in it")
	}
	return m, err
}

// measure reads the body of a moof box.
func measure(known map[uint32]track, moof []byte) (m Media, err error) {
	for traf := range children(moof, "traf") {
		id, base, ok := baseTime(traf)
		t, ours := known[id]
		if !ok || !ours {
			return m, errors.New("a fragment doesn't say when it starts, or of which track it is")
		}
		n, units, ok1 := t.samples(traf)
		end, ok2 := t.time(base + units)
		if !ok1 || !ok2 {
			return m, errors.New("a fragment's times make no sense")
		}
		if n > 0 {
			m.Add(Media{n, end})
		}
	}
	return m, nil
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
func leading(tracks map[uint32]track) (best track, err error) {
	for _, t := range tracks {
		if best.id == 0 || t.video && !best.video || t.video == best.video && t.id < best.id {
			best = t
		}
	}
	if best.id == 0 {
		return best, errors.New("there are no tracks in the file")
	}
	return best, nil
}

// start reads when the track starts in the body of a moof box, if it's in
// there.
func (t track) start(moof []byte) (time.Duration, bool) {
	for traf := range children(moof, "traf") {
		if id, base, ok := baseTime(traf); ok && id == t.id {
			return t.time(base)
		}
	}
	return 0, false
}
