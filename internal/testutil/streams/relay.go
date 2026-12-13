package streams

import (
	"net/http"
	"sync/atomic"
	"time"
)

// Relay serves MPEG-TS the way a live relay does: whoever connects gets
// what is on now, starting anywhere in a packet, until they leave.
type Relay struct {
	Data []byte
	// Join is the byte the first connection starts at. Later ones go on
	// where the last one stopped, as live television does.
	Join int
	// Chunk bytes are sent every Interval; zero sends everything at once.
	Chunk    int
	Interval time.Duration
	// StallAfter bytes the connection stays open but goes quiet. DropAfter
	// bytes it's cut. Zero: never. Both apply to the first connection only.
	StallAfter, DropAfter int

	conns atomic.Int32
	at    atomic.Int64
}

// Connections is how many connections there have been.
func (r *Relay) Connections() int { return int(r.conns.Load()) }

func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	first := r.conns.Add(1) == 1
	if first {
		r.at.Store(int64(r.Join))
	}
	w.Header().Set("Content-Type", "video/mp2t")
	flush := http.NewResponseController(w).Flush
	chunk := r.Chunk
	if chunk == 0 {
		chunk = len(r.Data)
	}
	for sent := 0; ; {
		at := int(r.at.Load())
		n := min(chunk, len(r.Data)-at)
		stall, drop := first && r.StallAfter > 0, first && r.DropAfter > 0
		if stall {
			n = min(n, r.StallAfter-sent)
		}
		if drop {
			n = min(n, r.DropAfter-sent)
		}
		if _, err := w.Write(r.Data[at : at+n]); err != nil {
			return
		}
		flush()
		sent += n
		r.at.Add(int64(n))
		switch {
		case stall && sent == r.StallAfter:
			<-req.Context().Done()
			return
		case drop && sent == r.DropAfter:
			panic(http.ErrAbortHandler)
		case at+n == len(r.Data):
			return // the programme is over
		}
		select {
		case <-time.After(r.Interval):
		case <-req.Context().Done():
			return
		}
	}
}
