package source

import (
	"bufio"
	"context"
	"io"
	"time"

	"fibre-recorder/internal/mediatime"
)

const (
	packet = mediatime.PacketSize
	// syncPackets in a row have to start with a sync byte before we trust
	// that they are packets.
	syncPackets = 4
	sniffLen    = packet * (syncPackets + 1)
	// maxChunk is the most a TS chunk holds, about 64 KiB of whole packets.
	maxChunk = packet * 348
	// maxJunk is how much may come, for stallAfter at most, before there
	// are packets again: a relay may have gone over to an error page.
	maxJunk = 1_000_000
)

// tsStart finds the first packet in b: the offset from which every packet
// in b starts with a sync byte, syncPackets of them at least.
func tsStart(b []byte) (int, bool) {
	for at := range min(packet, len(b)) {
		n := 0
		for i := at; i < len(b) && b[i] == mediatime.SyncByte; i += packet {
			n++
			if i+packet >= len(b) && n >= syncPackets {
				return at, true
			}
		}
	}
	return 0, false
}

// tsReader reads an MPEG-TS stream over one connection. Whoever connects to
// a running channel joins mid-packet, and servers skip bytes: it drops what
// isn't a whole packet.
type tsReader struct {
	l      *Live
	body   *body
	r      *bufio.Reader
	synced bool
	junk   int       // dropped since synced was lost
	lost   time.Time // when that was
	going  bool      // a chunk has been handed over
}

func (t *tsReader) next(ctx context.Context) (Chunk, error) {
	data, err := t.body.during(ctx, t.packets)
	if err != nil {
		return Chunk{}, err
	}
	c := Chunk{Data: data}
	if !t.going {
		c.Boundary, c.GapUnknown = true, t.l.last.valid
		t.l.info = Info{}
		t.going, t.l.last = true, position{valid: true, seq: -1}
	}
	return c, nil
}

// packets returns the packets that are there, at least one.
func (t *tsReader) packets() ([]byte, error) {
	for {
		if !t.synced {
			head, err := t.r.Peek(sniffLen)
			if err != nil {
				return nil, err
			}
			at, ok := tsStart(head)
			if !ok {
				at = packet // no packets here: look further on
			}
			t.r.Discard(at)
			if t.synced = ok; ok {
				t.junk = 0
			} else {
				now := t.l.o.Clock.Now()
				if t.junk == 0 {
					t.lost = now
				}
				if t.junk += at; t.junk > maxJunk || now.Sub(t.lost) >= stallAfter {
					return nil, ErrNotMedia
				}
				continue
			}
		}
		if _, err := t.r.Peek(packet); err != nil {
			return nil, err // a partial packet at the end is dropped
		}
		b, _ := t.r.Peek(t.r.Buffered() / packet * packet)
		n := 0
		for n < len(b) && b[n] == mediatime.SyncByte {
			n += packet
		}
		if n == 0 {
			t.synced = false
			continue
		}
		data := make([]byte, n)
		_, err := io.ReadFull(t.r, data)
		return data, err
	}
}

func (t *tsReader) close() { t.body.Close() }
