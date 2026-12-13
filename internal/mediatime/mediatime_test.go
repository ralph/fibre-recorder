package mediatime

import (
	"encoding/binary"
	"testing"
	"time"

	"fibre-recorder/internal/mpegts"
)

// pes is one TS packet that starts a PES packet with a PTS.
func pes(streamID byte, pts int64, adaptation int) []byte {
	p := make([]byte, mpegts.PacketSize)
	p[0], p[1], p[2], p[3] = mpegts.SyncByte, 0x41, 0, 0x10
	at := 4
	if adaptation >= 0 {
		p[3], p[4] = 0x30, byte(adaptation)
		at += 1 + adaptation
	}
	copy(p[at:], []byte{0, 0, 1, streamID, 0, 0, 0x80, 0x80, 5,
		0x21 | byte(pts>>30&7)<<1, byte(pts >> 22), 1 | byte(pts>>15)<<1, byte(pts >> 7), 1 | byte(pts)<<1})
	return p
}

func box(kind string, parts ...[]byte) []byte {
	b := make([]byte, 8)
	copy(b[4:], kind)
	for _, p := range parts {
		b = append(b, p...)
	}
	binary.BigEndian.PutUint32(b, uint32(len(b)))
	return b
}

func u32(v ...uint32) []byte {
	var b []byte
	for _, n := range v {
		b = binary.BigEndian.AppendUint32(b, n)
	}
	return b
}

func trak(id, timescale uint32, handler string) []byte {
	return box("trak", box("tkhd", u32(0, 0, 0, id)), box("mdia", box("mdhd", u32(0, 0, 0, timescale, 0)), box("hdlr", u32(0, 0), []byte(handler))))
}

func TestTS(t *testing.T) {
	const max33 = 1<<33 - 1
	for name, c := range map[string]struct {
		data []byte
		want time.Duration
	}{
		"audio only":       {pes(0xc0, 90_000, -1), time.Second},
		"AC-3, adaptation": {pes(0xbd, 180_000, 20), 2 * time.Second},
		"video wins":       {append(pes(0xc0, 90_000, -1), pes(0xe0, 270_000, 7)...), 3 * time.Second},
		"all bits":         {pes(0xe0, max33, -1), max33 * time.Second / 90_000},
	} {
		if got, ok := First(nil, c.data); !ok || got.t != c.want {
			t.Errorf("%s: %v %v, want %v", name, got.t, ok, c.want)
		}
	}
	for name, data := range map[string][]byte{"empty": nil, "half a packet": pes(0xe0, 1, -1)[:100], "adaptation fills it": pes(0xe0, 1, 0)[:5], "other stream": pes(0xbe, 1, -1)} {
		if _, ok := First(nil, data); ok {
			t.Errorf("%s: found a timestamp", name)
		}
	}
	// Across the wrap.
	a, _ := First(nil, pes(0xe0, max33-90_000+1, -1))
	b, _ := First(nil, pes(0xe0, 90_000, -1))
	if d := b.Sub(a); d != 2*time.Second {
		t.Errorf("wrap: %v", d)
	}
	if d := a.Sub(b); d != -2*time.Second {
		t.Errorf("wrap backwards: %v", d)
	}
}

func TestMP4(t *testing.T) {
	init := append(box("ftyp"), box("moov", trak(1, 48_000, "soun"), trak(2, 90_000, "vide"))...)
	traf := func(id uint32, version uint32, base []byte) []byte {
		return box("traf", box("tfhd", u32(0, id)), box("tfdt", u32(version<<24), base))
	}
	big := binary.BigEndian.AppendUint64(nil, 90_000*100_000)
	data := append(box("styp"), box("moof", box("mfhd"), traf(1, 0, u32(48_000)), traf(2, 1, big))...)
	if got, ok := First(init, data); !ok || got.t != 100_000*time.Second {
		t.Errorf("video: %v %v", got.t, ok)
	}
	if got, ok := First(init, box("moof", traf(1, 0, u32(72_000)))); !ok || got.t != 1500*time.Millisecond {
		t.Errorf("audio: %v %v", got.t, ok)
	}
	if _, ok := First(init, box("moof", traf(9, 0, u32(1)))); ok {
		t.Error("unknown track")
	}
	if _, ok := First(init, box("moof", traf(2, 1, []byte{255, 255, 255, 255, 255, 255, 255, 255}))); ok {
		t.Error("overflow accepted")
	}
}

func FuzzFirst(f *testing.F) {
	f.Add([]byte(nil), pes(0xe0, 5, 10))
	f.Add(box("moov", trak(1, 1, "vide")), box("moof", box("traf", box("tfhd", u32(0, 1)), box("tfdt", u32(0, 7)))))
	f.Fuzz(func(t *testing.T, init, data []byte) {
		if s, ok := First(init, data); ok && s.t < 0 {
			t.Fatal(s)
		}
	})
}
