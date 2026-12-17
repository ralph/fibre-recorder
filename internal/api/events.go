package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"fibre-recorder/internal/scheduler"
)

// The event channel (decision 48).
const (
	// MaxChannels is how many event channels may be open at once.
	MaxChannels = 64
	// keepAlive is how often an idle channel writes a comment, so that
	// proxies and NAT don't close it.
	keepAlive = 25 * time.Second
	// writeTimeout is how long a write may take before the channel ends.
	writeTimeout = 30 * time.Second
)

// channels counts the open event channels.
var channels atomic.Int64

// events is GET /api/v1/events: each recording that changes, as this
// caller may see it, as server-sent events (decision 48).
func (s *server) events(w http.ResponseWriter, r *http.Request) {
	if n := channels.Add(1); n > MaxChannels {
		channels.Add(-1)
		problem(w, http.StatusConflict, codeLimitReached, fmt.Sprintf("%d event channels are open already", MaxChannels))
		return
	}
	defer channels.Add(-1)
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no") // proxies like nginx would hold events back
	w.WriteHeader(http.StatusOK)
	c := caller(r)
	ch := &channel{w: w, rc: rc}
	ch.printf("retry: 3000\n\n")
	pos, err := strconv.ParseUint(r.Header.Get("Last-Event-ID"), 10, 64)
	resume := err == nil
	tick := time.NewTicker(keepAlive)
	defer tick.Stop()
	for ch.err == nil {
		changed := s.Recordings.Changed() // before Changes, so no change falls in between
		ids, upTo, ok := s.Recordings.Changes(c.Person.ID, pos)
		switch {
		case !ok || !resume:
			// Load the list now; what changes after it comes here.
			ch.event("reset", &upTo, struct{}{})
			resume = true
		case len(ids) > 0:
			for i, id := range ids {
				var seq *uint64 // only the batch's last event moves the client on
				if i == len(ids)-1 {
					seq = &upTo
				}
				rec, _, err := s.Recordings.Get(r.Context(), c.Person.ID, id)
				switch {
				case errors.Is(err, scheduler.ErrNotFound):
					ch.event("recording_removed", seq, map[string]string{"id": id})
				case err != nil:
					if r.Context().Err() == nil {
						s.internalError(w, r, err) // the headers are out: it only logs
					}
					return
				default:
					ch.event("recording", seq, toRecordingJSON(rec))
				}
			}
		}
		pos = upTo
		ch.flush()
		select {
		case <-changed:
		case <-tick.C:
			ch.printf(": keep-alive\n\n")
			ch.flush()
		case <-r.Context().Done():
			return
		case <-s.Done:
			return
		}
		if c.DeviceID != "" && !s.Auth.Active(c.DeviceID) {
			return // revoked meanwhile
		}
	}
}

// channel writes server-sent events, until one fails.
type channel struct {
	w   http.ResponseWriter
	rc  *http.ResponseController
	err error
}

func (c *channel) printf(format string, a ...any) {
	if c.err == nil {
		c.rc.SetWriteDeadline(time.Now().Add(writeTimeout)) // not supported in tests
		_, c.err = fmt.Fprintf(c.w, format, a...)
	}
}

// event writes one event; without an id, the client's last id stays.
func (c *channel) event(kind string, id *uint64, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		c.err = err
		return
	}
	if id != nil {
		c.printf("id: %d\n", *id)
	}
	c.printf("event: %s\ndata: %s\n\n", kind, data)
}

func (c *channel) flush() {
	if c.err == nil {
		c.rc.SetWriteDeadline(time.Now().Add(writeTimeout))
		c.err = c.rc.Flush()
	}
}
