package source

import (
	"bytes"
	"errors"
	"fmt"
	"slices"

	"fibre-recorder/internal/hls"
	"fibre-recorder/internal/mpegts"
)

// Packed audio segments (RFC 8216, 3.4) hold bare AAC: ADTS frames after an
// ID3 tag that says when the first one is presented, on the clock of the
// video's MPEG-TS timestamps. They are packed into MPEG-TS here, so they are
// lined up and recorded like separate TS audio.

// apple is the owner of the ID3 PRIV frame with the timestamp.
const apple = "com.apple.streaming.transportStreamTimestamp"

// packer packs one track's segments. Its state goes from one segment to the
// next: the continuity counters, and where the last segment ended.
type packer struct {
	w      mpegts.AudioWriter
	ended  bool  // the last segment's end is known
	endSeq int64 // its sequence number
	end    int64 // and its end (90 kHz)
}

// packedAAC reports whether b is a packed audio segment with AAC.
func packedAAC(b []byte) bool {
	_, _, rest := id3(b)
	return len(rest) >= 7 && rest[0] == 0xff && rest[1]&0xf6 == 0xf0 && sampleRate(rest) != 0 // a cut frame too
}

// pack turns a packed audio segment into MPEG-TS. A segment without a
// timestamp goes on from the end of the one before, if that's the one just
// before it; otherwise it can't be placed.
func (k *packer) pack(b []byte, s hls.Segment) ([]byte, error) {
	pts, stamped, rest := id3(b)
	if !stamped {
		if !k.ended || k.endSeq != s.Sequence-1 || s.Discontinuity {
			return nil, fmt.Errorf("%w: packed audio without a timestamp", ErrUnsupported)
		}
		pts = k.end
	}
	// About a tenth more than the frames: packet headers and PES headers.
	out := slices.Grow(k.w.Segment(), len(rest)*11/10+mpegts.PacketSize)
	// The next frame is due samples after from, at rate. A change of rate
	// starts the count anew.
	rate, samples, from := 0, int64(0), pts
	at := func() int64 { return from + samples*90_000/int64(rate) }
	for len(rest) > 0 {
		if _, _, after := id3(rest); len(after) < len(rest) {
			rest = after // a tag between frames
			continue
		}
		n := adts(rest)
		if n == 0 {
			break // cut short, or not AAC from here on
		}
		if rest[1]&1 == 0 && rest[6]&3 != 0 {
			// ffmpeg can't copy these into MP4 (aac_adtstoasc).
			return nil, fmt.Errorf("%w: ADTS frames with a checksum and several blocks", ErrUnsupported)
		}
		if r := sampleRate(rest); r != rate {
			if rate != 0 {
				from = at()
			}
			rate, samples = r, 0
		}
		out = k.w.Frame(out, rest[:n], at())
		samples += 1024 * int64(rest[6]&3+1)
		rest = rest[n:]
	}
	if rate == 0 {
		return nil, errors.New("a packed audio segment is cut short")
	}
	// Only a whole segment tells where the next one starts.
	k.ended, k.endSeq, k.end = len(rest) == 0, s.Sequence, at()
	return out, nil
}

// id3 reads the ID3 tags at the start of b and returns the timestamp in
// them, if there is one, and what comes after them.
func id3(b []byte) (pts int64, found bool, rest []byte) {
	for len(b) >= 10 && string(b[:3]) == "ID3" {
		version, flags := b[3], b[5]
		size, ok := syncsafe(b[6:10])
		if !ok || len(b) < 10+size {
			break
		}
		body := b[10 : 10+size]
		if version == 3 && flags&0x80 != 0 {
			body = resync(body) // the whole tag is unsynchronised
		}
		if flags&0x10 != 0 { // a footer
			size += 10
		}
		if flags&0x40 != 0 && len(body) >= 4 { // an extended header
			skip, ok := size32(body[:4], version)
			if version == 3 {
				skip += 4 // v2.3 doesn't count its size
			}
			if !ok || skip > len(body) {
				skip = len(body)
			}
			body = body[skip:]
		}
		for len(body) >= 10 && body[0] != 0 {
			id := string(body[:4])
			n, ok := size32(body[4:8], version)
			if !ok || n > len(body)-10 {
				break
			}
			if frame, ok := frameData(body[10:10+n], body[9], version, flags); id == "PRIV" && ok {
				owner, data, ok := bytes.Cut(frame, []byte{0})
				// 33 bits in 8 bytes; the others are 0.
				if ok && string(owner) == apple && len(data) == 8 && data[0]|data[1]|data[2]|data[3]&0xfe == 0 {
					pts, found = int64(data[3])<<32|int64(data[4])<<24|int64(data[5])<<16|int64(data[6])<<8|int64(data[7]), true
				}
			}
			body = body[10+n:]
		}
		b = b[min(len(b), 10+size):]
	}
	return pts, found, b
}

// frameData is the content of an ID3 frame, after what its format flags put
// before it. Compressed or encrypted frames can't be read.
func frameData(b []byte, format, version, tagFlags byte) ([]byte, bool) {
	skip := 0
	if version == 3 {
		if format&0xc0 != 0 {
			return nil, false
		}
		if format&0x20 != 0 { // a group
			skip = 1
		}
		return b[min(skip, len(b)):], true
	}
	if format&0x0c != 0 {
		return nil, false
	}
	if format&0x40 != 0 { // a group
		skip++
	}
	if format&0x01 != 0 { // its length
		skip += 4
	}
	b = b[min(skip, len(b)):]
	if format&0x02 != 0 || tagFlags&0x80 != 0 {
		b = resync(b)
	}
	return b, true
}

// resync undoes unsynchronisation: a 0 after each 0xff was put in.
func resync(b []byte) []byte {
	if !bytes.Contains(b, []byte{0xff, 0}) {
		return b
	}
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		out = append(out, b[i])
		if b[i] == 0xff && i+1 < len(b) && b[i+1] == 0 {
			i++
		}
	}
	return out
}

// size32 reads a size in an ID3 tag: plain in v2.3, syncsafe in v2.4.
func size32(b []byte, version byte) (int, bool) {
	if version == 3 {
		return int(b[0])<<24 | int(b[1])<<16 | int(b[2])<<8 | int(b[3]), true
	}
	return syncsafe(b)
}

// syncsafe reads a 28-bit number with 7 bits to a byte.
func syncsafe(b []byte) (int, bool) {
	n := 0
	for _, x := range b {
		if x&0x80 != 0 {
			return 0, false
		}
		n = n<<7 | int(x)
	}
	return n, true
}

// adts is the length of the ADTS frame at the start of b, 0 if there is
// none, or it's cut short.
func adts(b []byte) int {
	// Sync word, MPEG-4 or -2, layer 0; a header with or without a checksum.
	if len(b) < 7 || b[0] != 0xff || b[1]&0xf6 != 0xf0 || sampleRate(b) == 0 {
		return 0
	}
	n := int(b[3]&3)<<11 | int(b[4])<<3 | int(b[5])>>5
	if n < 7+2*int(b[1]&1^1) || n > len(b) {
		return 0
	}
	return n
}

// sampleRate is the sample rate in an ADTS header, 0 if it's not valid.
func sampleRate(b []byte) int {
	rates := [...]int{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}
	if i := int(b[2] >> 2 & 0xf); i < len(rates) {
		return rates[i]
	}
	return 0
}
