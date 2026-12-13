package mpegts

import (
	"bytes"
	"slices"
	"strings"
)

// Part is a stretch of a stream in one format.
type Part struct {
	Data []byte
	// Changed means that the format isn't the one of the part before. Data
	// then starts with the programme's tables and a keyframe, so it can be
	// read on its own. The first part that can be is Changed too: what
	// comes before it is the rest of a picture group whose start we missed.
	Changed bool
	// Programme lists the PIDs of the programme's streams, of any kind. It's
	// only set if Changed is.
	Programme []int
}

// Splitter looks for the places in a stream where the format changes: other
// streams in the programme, another video configuration (H.264 and HEVC SPS,
// HEVC PPS, MPEG-2 picture size), another AAC or Dolby configuration. ffmpeg
// writes one init section per run, so these need a new run (spec §6.3).
//
// The new format starts at a keyframe, even if another track or the list of
// streams changes before: a run can't begin with any other picture. Until then
// the old part goes on, without the packets that are in the new format.
//
// H.264 PPS don't count: they stay in the media, and some encoders keep
// changing them. The same goes for audio that is converted anyway.
type Splitter struct {
	pmtPID   int // 0: not known yet
	pat, pmt section
	tables   [2][]byte // packets of the last PAT and PMT
	entries  []entry
	pids     []int
	partPIDs []int // pids when the current part started
	streams  map[int]*stream
	started  bool // a part has
	settled  bool
	pending  bool // the format has changed, and the next keyframe starts a new part

	// What arrived since a video access unit began is held back until it's
	// clear whether that starts a new part.
	held    []byte
	changed bool // the next part starts a new format
	looking *stream
}

// stream is what is known about a stream's format.
type stream struct {
	kind   kind
	config string // "" until it has shown up
	shown  bool   // it has in this part
	fresh  bool   // its format is only in the part to come
	next   string // an audio configuration seen once
	es     []byte // the start of a video access unit
}

const (
	maxHeld = 512 * PacketSize
	maxES   = 16 << 10 // of an access unit, to look for its configuration in
)

// Push takes whole packets and returns what is clear so far.
func (s *Splitter) Push(data []byte) []Part {
	var out []Part
	clear := make([]byte, 0, len(s.held)+len(data))
	emit := func() {
		if len(clear) > 0 {
			part := Part{Data: clear, Changed: s.changed}
			if s.changed {
				part.Programme = s.partPIDs
			}
			out = append(out, part)
			clear, s.changed = nil, false
		}
	}
	for ; len(data) >= PacketSize; data = data[PacketSize:] {
		p := Packet(data[:PacketSize])
		v := s.packet(p)
		if v.unitStart {
			clear = s.release(clear)
		}
		if v.cut {
			emit()
			s.newPart()
			clear = slices.Concat(s.tables[0], s.tables[1])
		}
		if !v.drop || v.cut {
			s.held = append(s.held, p...)
		}
		if s.looking == nil || len(s.held) > maxHeld {
			s.looking = nil
			clear = s.release(clear)
		}
	}
	emit()
	return out
}

// release adds what was held back to the running part, except for the packets
// that are in the format of the next one.
func (s *Splitter) release(to []byte) []byte {
	for p := range slices.Chunk(s.held, PacketSize) {
		if st := s.streams[Packet(p).PID()]; st == nil || !st.fresh {
			to = append(to, p...)
		}
	}
	s.held = s.held[:0]
	return to
}

// Rest returns what is still held back, at the end of the stream.
func (s *Splitter) Rest() []byte { return s.held }

func (s *Splitter) newPart() {
	for _, st := range s.streams {
		st.shown = st.kind.video() && st.shown // the keyframe belongs to the new part
		st.fresh = false
	}
	s.partPIDs = s.pids
	s.changed, s.started, s.pending, s.settled = true, true, false, false
}

// Ready reports whether every stream of the programme has shown its format
// in this part.
func (s *Splitter) Ready() bool {
	for _, st := range s.streams {
		if !st.shown {
			return false
		}
	}
	return len(s.streams) > 0
}

// VideoReady is like Ready, but content without the audio: some programmes
// announce tracks that stay silent.
func (s *Splitter) VideoReady() bool {
	for _, st := range s.streams {
		if st.kind.video() && st.shown {
			return true
		}
	}
	return false
}

func (s *Splitter) hasVideo() bool {
	return slices.ContainsFunc(s.entries, func(e entry) bool { return e.kind.video() })
}

// Settle means that a run starts with the streams that have shown up by now:
// another one that does is a change.
func (s *Splitter) Settle() { s.settled = true }

// verdict is what a packet means.
type verdict struct {
	unitStart bool // a video access unit starts
	cut       bool // a new part starts, with what is held back or this packet
	drop      bool // tables of the format that is yet to start
}

func (s *Splitter) packet(p Packet) verdict {
	if p[0] != SyncByte {
		return verdict{}
	}
	pid := p.PID()
	switch {
	case pid == 0:
		if t, ok := s.pat.add(p); ok {
			if pmt, ok := parsePAT(t); ok {
				s.tables[0] = s.pat.packets
				if pmt != s.pmtPID {
					s.pmtPID = pmt
					s.pmt.drop()
				}
			}
		}
		return verdict{drop: s.pending}
	case pid == s.pmtPID:
		cut := false
		if t, ok := s.pmt.add(p); ok {
			if entries, pids, ok := parsePMT(t); ok {
				s.tables[1], s.pids = s.pmt.packets, pids
				cut = s.programme(entries)
			}
		}
		return verdict{cut: cut, drop: s.pending}
	}
	st := s.streams[pid]
	if st == nil {
		return verdict{}
	}
	payload, start, cut := p.Payload(), p.UnitStart(), false
	if payload != nil {
		if st.kind.video() {
			cut = s.video(st, payload, start)
		} else if start {
			if es, ok := elementary(payload); ok {
				cut = s.audio(st, es) && s.change(st)
			}
		}
	}
	return verdict{unitStart: start && st.kind.video(), cut: cut}
}

// programme takes the list of streams.
func (s *Splitter) programme(entries []entry) (cut bool) {
	if slices.Equal(entries, s.entries) {
		return false
	}
	first, old := s.entries == nil, s.streams
	s.entries, s.looking = entries, nil
	s.streams = map[int]*stream{}
	for _, e := range entries {
		if st := old[e.pid]; st != nil && st.kind == e.kind {
			s.streams[e.pid] = st
		} else {
			s.streams[e.pid] = &stream{kind: e.kind, fresh: !first}
		}
	}
	return !first && s.change(nil)
}

func (s *Splitter) video(st *stream, payload []byte, unitStart bool) bool {
	if unitStart {
		es, ok := elementary(payload)
		if !ok {
			return false
		}
		st.es = append(st.es[:0], es...)
		s.looking = st
	} else if s.looking == st {
		st.es = append(st.es, payload...)
	} else {
		return false
	}
	config, done := videoConfig(st.kind, st.es)
	if !done && len(st.es) < maxES {
		return false
	}
	s.looking = nil
	if config == "" {
		return false // no keyframe
	}
	return s.set(st, config) || s.pending
}

// change notes a change that isn't the video's own, and reports whether
// there is no keyframe to wait for.
func (s *Splitter) change(st *stream) (cut bool) {
	s.pending = s.hasVideo()
	if st != nil {
		st.fresh = s.pending
	}
	return !s.pending
}

func (s *Splitter) audio(st *stream, es []byte) bool {
	config := audioConfig(st.kind, es)
	if config == "" {
		return false
	}
	if config == st.config {
		if st.next != "" {
			st.next, st.fresh = "", false
		}
		st.shown = true
		return false
	}
	// One damaged header is no new format, but nothing to record either.
	if st.config != "" && config != st.next {
		st.next, st.fresh = config, true
		return false
	}
	st.next = ""
	return s.set(st, config)
}

// set notes a stream's configuration and reports whether that's a change.
func (s *Splitter) set(st *stream, config string) bool {
	old := st.config
	st.config, st.shown = config, true
	return old != config && (old != "" || s.settled || !s.started)
}

// videoConfig finds what a decoder has to know in the start of an access
// unit. done means that the pictures themselves have begun.
func videoConfig(k kind, es []byte) (config string, done bool) {
	if k == otherVideo {
		return "-", true
	}
	var sets []string
	for at := startCode(es); at >= 0; {
		unit := es[at:]
		if len(unit) == 0 {
			break
		}
		end, nal := startCode(unit), ""
		if end >= 0 { // parameter sets count only once they're complete
			nal = string(bytes.TrimRight(unit[:end-3], "\x00"))
		}
		switch k {
		case h264:
			switch t := unit[0] & 0x1f; {
			case t >= 1 && t <= 5:
				done = true
			case t == 7 && nal != "":
				sets = append(sets, nal)
			}
		case hevc:
			switch t := unit[0] >> 1 & 0x3f; {
			case t < 32:
				done = true
			case (t == 33 || t == 34) && nal != "":
				sets = append(sets, nal)
			}
		case mpeg2:
			switch {
			case unit[0] == 0xb3 && len(unit) >= 5:
				sets = append(sets, string(unit[1:4])+string(unit[4]&0x0f)) // size and frame rate
			case unit[0] == 0:
				done = true
			}
		}
		if done || end < 0 {
			break
		}
		at += end
	}
	if k == hevc && !slices.ContainsFunc(sets, func(n string) bool { return n[0]>>1&0x3f == 33 }) {
		return "", done // PPS alone don't say enough
	}
	if !done {
		return "", false // more may come
	}
	slices.Sort(sets)
	return strings.Join(slices.Compact(sets), "|"), true
}

// startCode is the offset after the first 00 00 01, or -1.
func startCode(b []byte) int {
	if i := bytes.Index(b, []byte{0, 0, 1}); i >= 0 {
		return i + 3
	}
	return -1
}

// audioConfig reads the header of the first frame, "" if there is none.
func audioConfig(k kind, es []byte) string {
	switch k {
	case otherAudio:
		return "-"
	case adts:
		if len(es) >= 4 && es[0] == 0xff && es[1]&0xf6 == 0xf0 {
			return string([]byte{'a', es[2] & 0xfd, es[3] & 0xc0}) // profile, sample rate, channels; not the private bit
		}
	case dolby:
		if len(es) < 8 || es[0] != 0x0b || es[1] != 0x77 {
			return ""
		}
		if bsid := es[5] >> 3; bsid > 10 { // E-AC-3
			return string([]byte{'e', es[4] & 0xcf}) // sample rate, channels; not the blocks per frame
		}
		acmod := es[6] >> 5
		lfe := 3 // where the LFE bit is, from the top of byte 6: after the mix levels
		if acmod&1 != 0 && acmod != 1 {
			lfe += 2
		}
		if acmod&4 != 0 {
			lfe += 2
		}
		if acmod == 2 {
			lfe += 2
		}
		on := (uint16(es[6])<<8 | uint16(es[7])) >> (15 - lfe) & 1
		return string([]byte{'d', es[4] & 0xc0, acmod, byte(on)})
	}
	return ""
}
