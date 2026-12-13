// Package mediatime reads the first media timestamp of an MPEG-TS or fMP4
// segment, so a separate audio rendition can be lined up with the video.
package mediatime

import (
	"time"

	"fibre-recorder/internal/mp4"
	"fibre-recorder/internal/mpegts"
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
	if len(data) > 0 && data[0] == mpegts.SyncByte {
		return firstTS(data)
	}
	return firstMP4(init, data)
}

func firstTS(data []byte) (first Stamp, found bool) {
	for ; len(data) >= mpegts.PacketSize; data = data[mpegts.PacketSize:] {
		p := mpegts.Packet(data[:mpegts.PacketSize])
		// PES header: 00 00 01, stream id, length (2), flags (2), header
		// length, then the PTS.
		h := p.Payload()
		if !p.UnitStart() || len(h) < 14 {
			continue
		}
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

func firstMP4(init, data []byte) (first Stamp, found bool) {
	tracks := mp4.Tracks(mp4.Find(init, "moov"))
	for traf := range mp4.Children(mp4.Find(data, "moof"), "traf") {
		id, base, ok := mp4.BaseTime(traf)
		tr, known := tracks[id]
		if !ok || !known {
			continue
		}
		at, ok := tr.Time(base)
		if !ok {
			continue
		}
		if tr.Video {
			return Stamp{t: at}, true
		}
		if !found {
			first, found = Stamp{t: at}, true
		}
	}
	return first, found
}
