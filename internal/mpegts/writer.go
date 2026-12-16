package mpegts

// AudioWriter writes one AAC stream as MPEG-TS, the way an HLS packager
// would: a PAT and a PMT at the start of each segment, and one PES packet
// per ADTS frame. It keeps the continuity counters from one segment to the
// next, so the segments make one stream.
type AudioWriter struct {
	cc [3]byte // by pid: PAT, PMT, audio
}

// The PIDs it writes.
const (
	patPID   = 0
	pmtPID   = 0x1000
	audioPID = 0x101
)

// streamTypeADTS is AAC in ADTS frames (ISO/IEC 13818-7).
const streamTypeADTS = 0x0f

// Segment starts a segment: it returns the PAT and the PMT.
func (w *AudioWriter) Segment() []byte {
	pat := psi(0x00, 1, []byte{0, 1, 0xe0 | pmtPID>>8, pmtPID & 0xff})
	pmt := psi(0x02, 1, []byte{
		0xe0 | audioPID>>8, audioPID & 0xff, // PCR PID
		0xf0, 0, // no programme descriptors
		streamTypeADTS, 0xe0 | audioPID>>8, audioPID & 0xff, 0xf0, 0,
	})
	out := w.packets(nil, patPID, 0, pat, -1)
	return w.packets(out, pmtPID, 1, pmt, -1)
}

// Frame appends an ADTS frame to out, presented at pts (90 kHz, 33 bits).
func (w *AudioWriter) Frame(out, frame []byte, pts int64) []byte {
	pts &= 1<<33 - 1
	n := 3 + 5 + len(frame) // flags, header length, PTS, the frame
	if n > 0xffff {
		n = 0 // unbounded, which only video may be; no ADTS frame is that long
	}
	pes := append([]byte{0, 0, 1, 0xc0, byte(n >> 8), byte(n), 0x80, 0x80, 5,
		0x21 | byte(pts>>30&7)<<1, byte(pts >> 22), 1 | byte(pts>>15)<<1, byte(pts >> 7), 1 | byte(pts)<<1}, frame...)
	return w.packets(out, audioPID, 2, pes, pts)
}

// psi is a PSI section with its checksum, after a pointer field: table id,
// then the extension (the transport stream id or programme number), then
// data.
func psi(table byte, extension int, data []byte) []byte {
	length := 5 + len(data) + 4
	s := append([]byte{table, 0xb0 | byte(length>>8), byte(length),
		byte(extension >> 8), byte(extension), 0xc1, 0, 0}, data...)
	crc := crc32(s)
	return append([]byte{0}, append(s, byte(crc>>24), byte(crc>>16), byte(crc>>8), byte(crc))...)
}

// packets cuts payload into packets of pid and appends them to out. The
// first one starts the unit, and carries pcr (90 kHz) unless it's negative.
// The last one is filled up with stuffing in its adaptation field.
func (w *AudioWriter) packets(out []byte, pid, counter int, payload []byte, pcr int64) []byte {
	for first := true; first || len(payload) > 0; first = false {
		var field []byte // the adaptation field after its length; nil: none
		if first && pcr >= 0 {
			// PCR flag, then the base (33 bits), 6 reserved bits, extension 0.
			field = []byte{0x10, byte(pcr >> 25), byte(pcr >> 17), byte(pcr >> 9), byte(pcr >> 1), byte(pcr<<7) | 0x7e, 0}
		}
		size := func() int { // of the adaptation field with its length
			if field == nil {
				return 0
			}
			return 1 + len(field)
		}
		n := min(len(payload), PacketSize-4-size())
		if stuff := PacketSize - 4 - size() - n; stuff > 0 {
			if field == nil {
				field, stuff = []byte{}, stuff-1 // only the length, 0
				if stuff > 0 {
					field, stuff = []byte{0}, stuff-1 // no flags
				}
			}
			for range stuff {
				field = append(field, 0xff)
			}
		}
		control := byte(0x10) // a payload
		if field != nil {
			control |= 0x20
		}
		start := byte(0)
		if first {
			start = 0x40
		}
		out = append(out, SyncByte, start|byte(pid>>8), byte(pid), control|w.cc[counter])
		w.cc[counter] = (w.cc[counter] + 1) & 0x0f
		if field != nil {
			out = append(append(out, byte(len(field))), field...)
		}
		out = append(out, payload[:n]...)
		payload = payload[n:]
	}
	return out
}
