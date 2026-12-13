package mpegts_test

import (
	"bytes"
	"fmt"
	"slices"
	"testing"
	"time"

	. "fibre-recorder/internal/mpegts"
	"fibre-recorder/internal/testutil/streams"
)

// split pushes data in pieces of n packets and puts the parts together,
// without what comes before the first one that starts cleanly.
func split(s *Splitter, data []byte, n int) [][]byte {
	out := [][]byte{nil}
	for piece := range slices.Chunk(data, n*PacketSize) {
		for _, p := range s.Push(piece) {
			if p.Changed {
				out = append(out, nil)
			}
			out[len(out)-1] = append(out[len(out)-1], p.Data...)
		}
	}
	for _, p := range s.Flush() {
		out[len(out)-1] = append(out[len(out)-1], p.Data...)
	}
	return out[1:]
}

func frames(t *testing.T, ts []byte) int    { return streams.Frames(t, ts, "-f", "mpegts") }
func format(t *testing.T, ts []byte) string { return streams.Tracks(t, ts, "-f", "mpegts") }

func TestSplitOnFormatChange(t *testing.T) {
	media := func(m streams.Media) []byte {
		m.Length = 2 * time.Second
		return m.TS(t)
	}
	small := media(streams.Media{})
	for name, c := range map[string]struct {
		a, b  []byte
		parts int
	}{
		"the same again":   {small, small, 1},
		"picture size":     {small, media(streams.Media{Size: "640x360"}), 2},
		"HEVC size":        {media(streams.Media{Video: "libx265"}), media(streams.Media{Video: "libx265", Size: "640x360"}), 2},
		"MPEG-2 size":      {media(streams.Media{Video: "mpeg2video", Audio: "mp2"}), media(streams.Media{Video: "mpeg2video", Audio: "mp2", Size: "640x360"}), 2},
		"codec":            {small, media(streams.Media{Video: "libx265"}), 2},
		"audio codec":      {small, media(streams.Media{Audio: "ac3"}), 2},
		"AAC channels":     {small, media(streams.Media{Channels: 1}), 2},
		"AC-3 channels":    {media(streams.Media{Audio: "ac3"}), media(streams.Media{Audio: "ac3", Channels: 6}), 2},
		"E-AC-3 channels":  {media(streams.Media{Audio: "eac3"}), media(streams.Media{Audio: "eac3", Channels: 6}), 2},
		"MP2 channels":     {media(streams.Media{Audio: "mp2"}), media(streams.Media{Audio: "mp2", Channels: 1}), 1}, // converted anyway
		"audio disappears": {small, media(streams.Media{Audio: "none"}), 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			data := slices.Concat(c.a, c.b)
			var whole [][]byte
			for _, n := range []int{1, 7, 348, len(data) / PacketSize} {
				var s Splitter
				parts := split(&s, data, n)
				if len(parts) != c.parts {
					t.Fatalf("%d packets at a time: %d parts, want %d", n, len(parts), c.parts)
				}
				if !s.Ready() || !s.VideoReady() {
					t.Error("not ready at the end")
				}
				if c.parts == 1 {
					if !bytes.HasSuffix(data, parts[0][2*PacketSize:]) || frames(t, parts[0]) != 100 {
						t.Error("changed the data")
					}
					continue
				}
				// Where only the audio changes, that shows after the first
				// keyframe, so the next one starts the part. No picture is lost, and every part reads as its own format.
				if whole == nil {
					whole = parts
					if a, b := frames(t, parts[0]), frames(t, parts[1]); a+b != 100 || b < 25 {
						t.Errorf("parts: %d and %d frames", a, b)
					}
					if a, b := format(t, parts[0]), format(t, parts[1]); a != format(t, c.a) || b != format(t, c.b) {
						t.Errorf("formats: %s and %s", a, b)
					}
				} else if !bytes.Equal(parts[0], whole[0]) || !bytes.Equal(parts[1], whole[1]) {
					t.Errorf("%d packets at a time: other parts", n)
				}
			}
		})
	}
}

// A track that shows up once a run has started isn't in its init section.
func TestLateTrack(t *testing.T) {
	ts := streams.Media{Length: 2 * time.Second}.TS(t)
	audio := 0x101
	var silent []byte
	for p := range slices.Chunk(ts, PacketSize) {
		if Packet(p).PID() != audio {
			silent = append(silent, p...)
		}
	}
	var s Splitter
	if got := split(&s, silent, 10); len(got) != 1 || s.Ready() || !s.VideoReady() {
		t.Fatalf("%d parts, ready %v, video %v", len(got), s.Ready(), s.VideoReady())
	}
	s.Settle([]int{0x100}, nil)
	if got := split(&s, ts, 10); len(got) != 1 {
		t.Errorf("%d new parts after the audio came", len(got))
	}
	// It plays, falls silent, is left out of the next run, and comes back.
	s = Splitter{}
	split(&s, ts, 10)
	if got := split(&s, silent, 10); len(got) != 0 {
		t.Fatalf("%d new parts in silence", len(got))
	}
	split(&s, streams.Media{Audio: "none", Size: "640x360", Length: time.Second}.TS(t), 10)
	split(&s, silent, 10)
	s.Settle([]int{0x100}, nil)
	if got := split(&s, ts, 10); len(got) != 1 {
		t.Errorf("%d new parts after the audio came back", len(got))
	}
}

// What isn't copied may change without a new part.
func TestIgnoredTrack(t *testing.T) {
	a := streams.Media{Length: 2 * time.Second}.TS(t)
	b := streams.Media{Length: 2 * time.Second, Channels: 1}.TS(t)
	for _, ignored := range [][]int{nil, {0x101}} {
		var s Splitter
		split(&s, a, 7)
		s.Settle([]int{0x100, 0x101}[:2-len(ignored)], ignored)
		if got := split(&s, b, 7); len(got) != 1-len(ignored) {
			t.Errorf("ignored %v: %d new parts", ignored, len(got))
		}
	}
}

// Whoever joins a running stream lands in the middle of a picture group.
func TestStartsAtKeyframe(t *testing.T) {
	ts := streams.Media{Length: 3 * time.Second}.TS(t)
	var s Splitter
	if parts := split(&s, ts[200*PacketSize:], 7); len(parts) != 1 || frames(t, parts[0]) != 50 {
		t.Errorf("%d parts", len(parts))
	}
	s = Splitter{}
	if parts := s.Push(ts); len(parts) != 2 || parts[0].Changed || !parts[1].Changed || !slices.Equal(parts[1].Programme, []int{0x100, 0x101}) {
		t.Errorf("parts %v", parts)
	}
	s = Splitter{}
	if parts := split(&s, streams.Media{Video: "none", Length: time.Second}.TS(t), 7); len(parts) != 1 || !s.Ready() || s.VideoReady() {
		t.Errorf("radio: %d parts", len(parts))
	}
}

// Audio that changes in the middle of a picture group waits for the next
// keyframe, and the video goes on until then.
func TestAudioChangeBetweenKeyframes(t *testing.T) {
	a := streams.Media{Length: 2 * time.Second}.TS(t)
	b := streams.Media{Length: 2 * time.Second, Channels: 1}.TS(t)
	var audio [][]byte
	for p := range slices.Chunk(b, PacketSize) {
		if Packet(p).PID() == 0x101 {
			audio = append(audio, p)
		}
	}
	var data []byte
	seen := 0
	for p := range slices.Chunk(a, PacketSize) {
		if Packet(p).PID() == 0x101 {
			if seen++; seen > 20 && seen < len(audio) {
				p = audio[seen]
			}
		}
		data = append(data, p...)
	}
	var s Splitter
	parts := split(&s, data, 7)
	if len(parts) != 2 {
		t.Fatalf("%d parts", len(parts))
	}
	first, second := frames(t, parts[0]), frames(t, parts[1])
	if first+second != 50 || second%25 != 0 || second == 0 {
		t.Errorf("%d and %d frames, want a cut at a keyframe", first, second)
	}
}

// Damage must not look like a new format.
func TestDamage(t *testing.T) {
	ts := streams.Media{Length: 2 * time.Second, Audio: "ac3"}.TS(t)
	for seed := range 20 {
		bad := bytes.Clone(ts)
		for i := seed * 31; i+PacketSize <= len(bad); i += 97 * PacketSize {
			at := i - i%PacketSize
			p := Packet(bad[at : at+PacketSize])
			if p.UnitStart() && p.PID() == 0x100 {
				continue // a damaged SPS can't be told from a new one
			}
			copy(p[10:], fmt.Sprintf("damage %d", seed))
		}
		var s Splitter
		if got := split(&s, bad, 13); len(got) != 1 {
			t.Errorf("seed %d: %d parts", seed, len(got))
		}
	}
}

func FuzzSplitter(f *testing.F) {
	f.Add(bytes.Repeat([]byte{SyncByte, 0x40, 0, 0x10, 0, 0, 0xb0, 13, 0, 1, 0xc1, 0, 0}, 60), 1)
	f.Fuzz(func(t *testing.T, data []byte, n int) {
		data = data[:len(data)/PacketSize*PacketSize]
		var s Splitter
		for _, p := range split(&s, data, 1+(n&7)) {
			if len(p)%PacketSize != 0 {
				t.Errorf("a part of %d bytes", len(p))
			}
		}
	})
}

// Two programmes may have their PMTs on the same PID.
func TestSharedPMTPID(t *testing.T) {
	ts := streams.Media{Length: 2 * time.Second}.TS(t)
	var pmtPID int
	var other, both []byte
	for p := range slices.Chunk(ts, PacketSize) {
		pid, payload := Packet(p).PID(), Packet(p).Payload()
		if pid == 0 {
			pmtPID = int(payload[11]&0x1f)<<8 | int(payload[12])
		}
		both = append(both, p...)
		if pid != 0 && pid == pmtPID {
			if other == nil { // another number, another stream
				other = bytes.Clone(p)
				section := Packet(other).Payload()[1:]
				size := 3 + int(section[1]&0x0f)<<8 + int(section[2])
				section[4]++
				section[14]++ // a PID that isn't there
				copy(section[size-4:], []byte{0, 0, 0, 0})
				crc := CRC32(section[:size-4])
				copy(section[size-4:], []byte{byte(crc >> 24), byte(crc >> 16), byte(crc >> 8), byte(crc)})
			}
			both = append(both, other...)
		}
	}
	var s Splitter
	if parts := split(&s, both, 7); len(parts) != 1 || frames(t, parts[0]) != 50 {
		t.Errorf("%d parts", len(parts))
	}
}
