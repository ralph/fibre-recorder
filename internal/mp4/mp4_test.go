package mp4

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"testing"
	"time"

	. "fibre-recorder/internal/testutil/boxes"
)

// traf has count samples of length each.
func traf(id uint32, base uint32, count, each uint32) []byte {
	return Box("traf", Box("tfhd", U32(0, id)), Box("tfdt", U32(0, base)), Box("trun", U32(0x300, count), bytes.Repeat(U32(each, 100), int(count))))
}

var moov = Box("moov", Trak(1, 48_000, "soun"), Trak(2, 90_000, "vide"))

func read(b []byte) (Layout, error) { return Read(bytes.NewReader(b), int64(len(b))) }

func TestRead(t *testing.T) {
	ftyp, mdat := Box("ftyp", U32(1)), Box("mdat", make([]byte, 100))
	init := slices.Concat(ftyp, moov)
	sound := Box("moof", traf(1, 0, 10, 1024))
	a := Box("moof", traf(2, 0, 25, 3600), traf(1, 0, 47, 1024))
	b := Box("moof", traf(2, 90_000, 20, 3600))
	late := Box("moof", traf(1, 72_000, 12, 2000)) // ends 0.2 s after the picture
	l, err := read(slices.Concat(init, sound, mdat, a, mdat, b, mdat, late, mdat, Box("mfra")))
	if err != nil {
		t.Fatal(err)
	}
	at := int64(len(init))
	first := int64(len(sound) + len(mdat) + len(a) + len(mdat)) // with the sound before it
	want := []Fragment{{at, first, 0, time.Second}, {at + first, int64(len(b) + len(mdat) + len(late) + len(mdat)), time.Second, time.Second}}
	if l.Init != at || len(l.Fragments) != 2 || l.Fragments[0] != want[0] || l.Fragments[1] != want[1] || l.Samples != 10+25+47+20+12 || l.Duration() != 2*time.Second {
		t.Errorf("got  %+v\nwant %+v", l, want)
	}
	for name, data := range map[string][]byte{
		"nothing":       nil,
		"no fragments":  init,
		"not a movie":   []byte("<html></html>"),
		"no moov":       slices.Concat(ftyp, a, mdat),
		"no tracks":     slices.Concat(ftyp, Box("moov"), a, mdat),
		"a plain MP4":   slices.Concat(init, mdat),
		"cut short":     slices.Concat(init, a, mdat[:50]),
		"half a header": slices.Concat(init, a, mdat, []byte{0, 0}),
		"no progress":   slices.Concat(init, a, mdat, a, mdat),
		"no time":       slices.Concat(init, Box("moof", Box("traf", Box("tfhd", U32(0, 2)))), mdat),
		"bad trun":      slices.Concat(init, Box("moof", Box("traf", Box("tfhd", U32(0, 2)), Box("tfdt", U32(0, 0)), Box("trun", U32(0x300, 1000)))), mdat),
	} {
		if l, err := read(data); err == nil {
			t.Errorf("%s: %+v", name, l)
		}
	}
}

// How long samples last may be in the trun, the tfhd or the trex.
func TestSampleDurations(t *testing.T) {
	tfdt := Box("tfdt", U32(1<<24, 0, 0))
	for name, c := range map[string][]byte{
		"trex": Box("traf", Box("tfhd", U32(0, 2)), tfdt, Box("trun", U32(0, 10))),
		"tfhd": Box("traf", Box("tfhd", U32(0x2b, 2, 0, 0, 1, 1800)), tfdt, Box("trun", U32(0, 20))),
		"trun": Box("traf", Box("tfhd", U32(0, 2)), tfdt, Box("trun", U32(0xf05, 2, 7, 7, 9000, 1, 1, 1, 27_000, 1, 1, 1))),
	} {
		m := Box("moov", Trak(2, 90_000, "vide"), Box("mvex", Box("trex", U32(0, 2, 1, 3600, 0, 0))))
		l, err := read(slices.Concat(m, Box("moof", c), Box("mdat")))
		if err != nil || l.Fragments[0].Duration != 400*time.Millisecond {
			t.Errorf("%s: %+v, %v", name, l, err)
		}
	}
}

// huge is a file with 5 GB between its headers that aren't there.
type huge struct{ before, after []byte }

func (h huge) ReadAt(b []byte, at int64) (int, error) {
	if n := int64(len(h.before)); at < n {
		return bytes.NewReader(h.before).ReadAt(b, at)
	} else if at >= n+5<<30 {
		return bytes.NewReader(h.after).ReadAt(b, at-n-5<<30)
	}
	return 0, errors.New("why would anyone read that?")
}

func TestLargeFile(t *testing.T) {
	a := Box("moof", traf(2, 0, 25, 3600))
	b := slices.Concat(Box("moof", traf(2, 90_000, 25, 3600)), Box("mdat"))
	mdat := binary.BigEndian.AppendUint64(append(U32(1), "mdat"...), 5<<30+16)
	h := huge{slices.Concat(moov, a, mdat), b}
	l, err := Read(h, int64(len(h.before)+len(h.after))+5<<30)
	if err != nil || len(l.Fragments) != 2 || l.Fragments[1].Offset != int64(len(h.before))+5<<30 || l.Fragments[1].Size != int64(len(b)) {
		t.Errorf("%+v, %v", l, err)
	}
}

func TestMeasure(t *testing.T) {
	media := slices.Concat(Box("styp"), Box("sidx"), Box("moof", traf(2, 0, 25, 3600), traf(1, 24_000, 47, 1024)), Box("mdat"), Box("moof", traf(1, 72_128, 3, 1024)), Box("mdat"))
	measure := func(b []byte) (Media, error) { return Measure(moov, bytes.NewReader(b), int64(len(b))) }
	// The sound ends last: at 75,200 of 48,000.
	if m, err := measure(media); m.Samples != 75 || m.End.Round(time.Millisecond) != 1567*time.Millisecond || err != nil {
		t.Errorf("%+v, %v", m, err)
	}
	for name, b := range map[string][]byte{
		"cut short":     media[:len(media)-2],
		"nothing in it": Box("free", make([]byte, 1000)),
		"other track":   slices.Concat(Box("moof", traf(3, 0, 1, 1)), Box("mdat")),
	} {
		if m, err := measure(b); err == nil {
			t.Errorf("%s: %+v", name, m)
		}
	}
}

func FuzzRead(f *testing.F) {
	f.Add(slices.Concat(moov, Box("moof", traf(2, 0, 2, 3600)), Box("mdat"), Box("moof", traf(2, 7200, 2, 3600)), Box("mdat")))
	f.Fuzz(func(t *testing.T, b []byte) {
		l, err := read(b)
		if err != nil {
			return
		}
		end := l.Init
		for _, f := range l.Fragments {
			if f.Offset < end || f.Size <= 0 || f.Duration <= 0 {
				t.Fatalf("%+v", l)
			}
			if end = f.Offset + f.Size; end > int64(len(b)) {
				t.Fatalf("%+v", l)
			}
		}
	})
}
