package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/ralph/fibre-recorder/internal/auth"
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

// channels are the open event channels, by device ("" for the admin), so
// that a revocation ends them.
type channels struct {
	mu   sync.Mutex
	n    int
	ends map[string]map[*context.CancelFunc]bool
}

// open counts a channel in, if there's room. end ends it.
func (cs *channels) open(device string, end *context.CancelFunc) bool {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.n >= MaxChannels {
		return false
	}
	cs.n++
	if cs.ends == nil {
		cs.ends = map[string]map[*context.CancelFunc]bool{}
	}
	if cs.ends[device] == nil {
		cs.ends[device] = map[*context.CancelFunc]bool{}
	}
	cs.ends[device][end] = true
	return true
}

func (cs *channels) close(device string, end *context.CancelFunc) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.n--
	delete(cs.ends[device], end)
	if len(cs.ends[device]) == 0 {
		delete(cs.ends, device)
	}
}

// endDevice ends a revoked device's channels.
func (cs *channels) endDevice(device string) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	for end := range cs.ends[device] {
		(*end)()
	}
}

// events is GET /api/v1/events: each recording and series that changes, as this
// caller may see it, as server-sent events (decision 48).
func (s *server) events(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength != 0 { // the server could wait for it while the channel runs
		problem(w, http.StatusBadRequest, codeInvalidRequest, "no body")
		return
	}
	c := caller(r)
	ctx, end := context.WithCancel(r.Context())
	defer end()
	if !s.channels.open(c.DeviceID, &end) {
		problem(w, http.StatusConflict, codeLimitReached, fmt.Sprintf("%d event channels are open already", MaxChannels))
		return
	}
	defer s.channels.close(c.DeviceID, &end)
	if c.DeviceID != "" { // revoked since it was let in, before its channel counted
		active, err := s.Auth.Active(ctx, c.DeviceID)
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		if !active {
			tokenInvalid(w)
			return
		}
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no") // proxies like nginx would hold events back
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead { // ServeMux routes HEAD here, too
		return
	}
	ch := &channel{w: w, rc: http.NewResponseController(w)}
	// The connection may serve other requests after this one, and the
	// server only resets write deadlines with a WriteTimeout.
	defer ch.rc.SetWriteDeadline(time.Time{})
	// Ending it, as on a revocation or when the server stops, also ends a
	// write that hangs. The handler waits for that, as the writer mustn't be
	// used after it returns.
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { defer close(stopped); ch.rc.SetWriteDeadline(time.Now()) })
	defer func() {
		if !stop() {
			<-stopped
		}
	}()
	go func() {
		select {
		case <-s.Done:
			end()
		case <-ctx.Done():
		}
	}()
	ch.printf("retry: 3000\n\n")
	pos := r.Header.Get("Last-Event-ID")
	tick := time.NewTicker(keepAlive)
	defer tick.Stop()
	asked := map[string]bool{}         // the pair requests this channel has shown
	recordings, requests := true, true // what to look at again; the tick looks at both
	var changed, asking <-chan struct{}
	for {
		if recordings {
			changed = s.Recordings.Changed() // before Changes, so no change falls in between
			if !s.sendChanges(ctx, ch, c.Person.ID, &pos) {
				return
			}
		}
		if requests {
			if ctx.Err() != nil { // revoked: nothing more for it
				return
			}
			asking = s.Requests.Changed()
			var open []auth.Request
			if s.Config().PairRequests() { // switched off: those shown are gone
				open = s.Requests.Open()
			}
			asked = showRequests(ch, asked, open)
		}
		if ch.flush(); ch.err != nil {
			return
		}
		recordings, requests = false, false
		select {
		case <-changed:
			recordings = true
		case <-asking:
			requests = true
		case <-tick.C:
			ch.printf(": keep-alive\n\n")
			recordings, requests = true, true
		case <-ctx.Done(): // the client went, or the device was revoked
			return
		case <-s.Done:
			return
		}
	}
}

// sendChanges sends what changed of the recordings and series since pos, and moves pos
// on. False if the channel can't go on.
func (s *server) sendChanges(ctx context.Context, ch *channel, person string, pos *string) bool {
	shown, upTo, ok, err := s.Recordings.Changes(ctx, person, *pos)
	if err != nil {
		if ctx.Err() == nil { // the headers are out: only the log hears of it
			s.Log.Error("event channel failed", "err", err)
		}
		return false
	}
	if !ok { // load the list now; what changes after it comes here
		ch.printf("id: %s\n", upTo)
		ch.event("reset", struct{}{})
	}
	if ok && len(shown) == 0 && upTo != *pos {
		ch.printf("id: %s\n\n", upTo) // moves the client on without an event
	}
	for i, c := range shown {
		if ctx.Err() != nil {
			return false
		}
		if i == len(shown)-1 { // only the batch's last event moves the client on
			ch.printf("id: %s\n", upTo)
		}
		switch {
		case c.Recording != nil:
			ch.event("recording", toRecordingJSON(c.Recording))
		case c.Series != nil:
			ch.event("series", toSeriesJSON(c.Series))
		case c.OfSeries:
			ch.event("series_removed", map[string]string{"id": c.ID})
		default:
			ch.event("recording_removed", map[string]string{"id": c.ID})
		}
	}
	*pos = upTo
	return true
}

// showRequests sends the pair requests that are new since the channel last
// showed them, and those that are gone (decision 51b). They have no ids: a
// channel that opens again gets the open ones first.
func showRequests(ch *channel, asked map[string]bool, open []auth.Request) map[string]bool {
	now := map[string]bool{}
	for _, r := range open {
		now[r.ID] = true
		if !asked[r.ID] {
			ch.event("pair_request", toPairRequestJSON(r))
		}
	}
	for id := range asked {
		if !now[id] {
			ch.event("pair_request_removed", map[string]string{"id": id})
		}
	}
	return now
}

// channel writes server-sent events, until one fails.
type channel struct {
	w       http.ResponseWriter
	rc      *http.ResponseController
	written bool // since the last flush
	err     error
}

func (c *channel) printf(format string, a ...any) {
	if c.err == nil {
		c.rc.SetWriteDeadline(time.Now().Add(writeTimeout)) // not supported in tests
		_, c.err = fmt.Fprintf(c.w, format, a...)
		c.written = true
	}
}

func (c *channel) event(kind string, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		c.err = err
		return
	}
	c.printf("event: %s\ndata: %s\n\n", kind, data)
}

func (c *channel) flush() {
	if c.err == nil && c.written {
		c.rc.SetWriteDeadline(time.Now().Add(writeTimeout))
		c.err, c.written = c.rc.Flush(), false
	}
}
