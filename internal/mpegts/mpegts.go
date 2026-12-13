// Package mpegts reads as much of an MPEG transport stream as capture needs:
// packets, the programme's streams, and the places where their format
// changes.
package mpegts

import "slices"

// PacketSize is the size of a packet, SyncByte its first byte.
const (
	PacketSize = 188
	SyncByte   = 0x47
)

// Packet is one packet of PacketSize bytes.
type Packet []byte

// PID tells which stream the packet belongs to.
func (p Packet) PID() int { return int(p[1]&0x1f)<<8 | int(p[2]) }

// UnitStart reports whether a PES packet or section starts in this packet.
func (p Packet) UnitStart() bool { return p[1]&0x40 != 0 }

// Payload is the packet's content after the headers, nil without one.
func (p Packet) Payload() []byte {
	const hasPayload, hasAdaptation, scrambled, broken = 0x10, 0x20, 0xc0, 0x80
	if p[0] != SyncByte || p[1]&broken != 0 || p[3]&scrambled != 0 || p[3]&hasPayload == 0 {
		return nil
	}
	at := 4
	if p[3]&hasAdaptation != 0 {
		at += 1 + int(p[4])
	}
	if at >= PacketSize {
		return nil
	}
	return p[at:]
}

// elementary is what follows the header of a PES packet, as far as it's in
// its first transport packet.
func elementary(payload []byte) ([]byte, bool) {
	if len(payload) < 9 || payload[0] != 0 || payload[1] != 0 || payload[2] != 1 || len(payload) < 9+int(payload[8]) {
		return nil, false
	}
	return payload[9+int(payload[8]):], true
}

// section collects a PSI section (PAT, PMT) from packets.
type section struct {
	buf     []byte
	packets []byte // the packets it came in
}

const maxSection = 1024 // of PAT and PMT

// add takes a packet and returns the section once it's complete and intact.
func (s *section) add(p Packet) ([]byte, bool) {
	payload := p.Payload()
	if payload == nil {
		return nil, false
	}
	if p.UnitStart() {
		skip := 1 + int(payload[0])
		if skip > len(payload) {
			s.drop()
			return nil, false
		}
		s.buf, s.packets = append([]byte(nil), payload[skip:]...), append([]byte(nil), p...)
	} else if s.buf == nil {
		return nil, false
	} else {
		s.buf, s.packets = append(s.buf, payload...), append(s.packets, p...)
	}
	if len(s.buf) < 3 {
		return nil, false
	}
	size := 3 + int(s.buf[1]&0x0f)<<8 + int(s.buf[2])
	if size > maxSection || size < 12 {
		s.drop()
		return nil, false
	}
	if len(s.buf) < size {
		return nil, false
	}
	done := s.buf[:size]
	s.buf = nil
	// current_next_indicator: not a table that applies later.
	return done, crc32(done) == 0 && done[5]&1 == 1
}

func (s *section) drop() { s.buf = nil }

// crc32 is the MPEG-2 one; 0 over a section with its checksum.
func crc32(b []byte) uint32 {
	crc := ^uint32(0)
	for _, x := range b {
		crc ^= uint32(x) << 24
		for range 8 {
			if crc&(1<<31) != 0 {
				crc = crc<<1 ^ 0x04c11db7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// parsePAT returns the PMT's PID of the first programme.
func parsePAT(s []byte) (int, bool) {
	if s[0] != 0 {
		return 0, false
	}
	for e := s[8 : len(s)-4]; len(e) >= 4; e = e[4:] {
		if e[0] != 0 || e[1] != 0 { // 0 is the network table
			return int(e[2]&0x1f)<<8 | int(e[3]), true
		}
	}
	return 0, false
}

type kind byte

const (
	other kind = iota
	h264
	hevc
	mpeg2
	adts
	dolby      // AC-3, E-AC-3
	otherVideo // we don't look inside
	otherAudio // nor here: these are converted, whatever they change to
)

func (k kind) video() bool { return k == h264 || k == hevc || k == mpeg2 || k == otherVideo }

type entry struct {
	pid  int
	kind kind
}

// parsePMT lists the audio and video streams of a programme, and the PIDs of
// all of them.
func parsePMT(s []byte) (out []entry, pids []int, ok bool) {
	if s[0] != 2 || len(s) < 16 {
		return nil, nil, false
	}
	body := s[12 : len(s)-4]
	skip := int(s[10]&0x0f)<<8 | int(s[11])
	if skip > len(body) {
		return nil, nil, false
	}
	for body = body[skip:]; len(body) >= 5; {
		n := int(body[3]&0x0f)<<8 | int(body[4])
		if 5+n > len(body) {
			return nil, nil, false
		}
		e := entry{int(body[1]&0x1f)<<8 | int(body[2]), streamKind(body[0], body[5:5+n])}
		pids = append(pids, e.pid)
		if e.kind != other {
			out = append(out, e)
		}
		body = body[5+n:]
	}
	slices.SortFunc(out, func(a, b entry) int { return a.pid - b.pid })
	return out, pids, true
}

func streamKind(streamType byte, descriptors []byte) kind {
	switch streamType {
	case 0x01, 0x02:
		return mpeg2
	case 0x1b:
		return h264
	case 0x24:
		return hevc
	case 0x10, 0x21, 0x42, 0xd1, 0xea: // MPEG-4 part 2, JPEG 2000, AVS, Dirac, VC-1
		return otherVideo
	case 0x0f:
		return adts
	case 0x03, 0x04, 0x11: // MPEG audio, LATM
		return otherAudio
	case 0x81, 0x87: // ATSC
		return dolby
	case 0x06: // private data: the descriptors tell (DVB)
		for d := descriptors; len(d) >= 2 && 2+int(d[1]) <= len(d); d = d[2+int(d[1]):] {
			switch d[0] {
			case 0x6a, 0x7a:
				return dolby
			case 0x7b, 0x7c: // DTS, AAC
				return otherAudio
			case 0x05: // registration
				switch string(d[2 : 2+int(d[1])]) {
				case "AC-3", "EAC3":
					return dolby
				case "HEVC":
					return hevc
				}
			}
		}
	}
	return other
}
