package api

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/config"
)

// sse is one server-sent event.
type sse struct{ kind, id, data string }

// listen opens the event channel with token, after lastID ("" for none).
// The channel closes when the server ends the connection.
func (f *fixture) listen(t *testing.T, token, lastID string) <-chan sse {
	t.Helper()
	srv := httptest.NewServer(f.h)
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("%d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	out := make(chan sse, 100)
	go func() {
		defer close(out)
		defer resp.Body.Close()
		var e sse
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			field, value, _ := strings.Cut(sc.Text(), ": ")
			switch field {
			case "":
				if e.kind != "" || e.id != "" { // an id alone is kind ""
					out <- e
				}
				e = sse{}
			case "event":
				e.kind = value
			case "id":
				e.id = value
			case "data":
				e.data = value
			}
		}
	}()
	return out
}

// until reads events until one matches, and returns it.
func until(t *testing.T, events <-chan sse, match func(sse) bool) sse {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case e, ok := <-events:
			if !ok {
				t.Fatal("the channel ended")
			}
			if match(e) {
				return e
			}
		case <-timeout:
			t.Fatal("no such event")
		}
	}
}

func about(kind, id string) func(sse) bool {
	return func(e sse) bool { return e.kind == kind && strings.Contains(e.data, `"id":"`+id+`"`) }
}

// ended waits until the server ends the channel.
func ended(t *testing.T, events <-chan sse) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case _, ok := <-events:
			if !ok {
				return
			}
		case <-timeout:
			t.Fatal("the channel goes on")
		}
	}
}

// book books a recording on channel from start to 23:00 and returns its id.
func (f *fixture) book(t *testing.T, token, channel, start string) string {
	t.Helper()
	rec := f.do("POST", "/api/v1/recordings", token, `{"channel_id":"`+channel+`","title":"News","start_at":"`+start+`","end_at":"2026-12-14T23:00:00Z"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	return decode[recordingResp](t, rec.Body.String()).ID
}

func TestEventChannel(t *testing.T) {
	f := newFixture(t, nil)
	_, channel, _ := f.withChannels(t)
	book := func(start string) string { return f.book(t, f.admin, channel, start) }

	// Without an id: reset first, then what changes.
	events := f.listen(t, f.admin, "")
	if e := until(t, events, func(sse) bool { return true }); e.kind != "reset" || e.id == "" {
		t.Fatalf("first: %+v", e)
	}
	one := book("2026-12-14T21:00:00Z")
	e := until(t, events, about("recording", one))
	if e.id == "" || !strings.Contains(e.data, `"status":"scheduled"`) {
		t.Errorf("%+v", e)
	}

	// Resumed: what changed meanwhile, and no reset.
	two := book("2026-12-14T22:00:00Z")
	resumed := f.listen(t, f.admin, e.id)
	if got := until(t, resumed, func(sse) bool { return true }); !about("recording", two)(got) {
		t.Errorf("resumed with %+v", got)
	}

	// An id it can't tell from: reset.
	for _, id := range []string{"999999999", "x", "-1"} {
		if got := until(t, f.listen(t, f.admin, id), func(sse) bool { return true }); got.kind != "reset" {
			t.Errorf("%q: %+v", id, got)
		}
	}

	// Deleted: removed.
	if rec := f.do("DELETE", "/api/v1/recordings/"+one, f.admin, ""); rec.Code >= 300 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	until(t, events, about("recording_removed", one))

	// The server stops: the channel ends.
	close(f.done)
	ended(t, events)
}

// With separate, others' recordings don't come either.
func TestEventChannelSeparate(t *testing.T) {
	f := newFixture(t, func(c *config.Config) { c.Recording.Separate = true })
	_, ada := f.pair(t, "Ada")
	_, ben := f.pair(t, "Ben")
	_, channel, _ := f.withChannels(t)
	for _, who := range []string{ada, ben} {
		if rec := f.do("POST", "/api/v1/playlists", who, `{"name":"Home","url":"`+testPlaylistURL+`"}`); rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
	}
	bens := f.listen(t, ben, "")
	until(t, bens, func(e sse) bool { return e.kind == "reset" })
	adas := f.book(t, ada, channel, "2026-12-14T21:00:00Z")
	// Not hers to Ben: his id moves on, without an event.
	if e := until(t, bens, func(sse) bool { return true }); e.kind != "" || e.id == "" {
		t.Errorf("Ben got %+v", e)
	}
	f.do("DELETE", "/api/v1/recordings/"+adas, ada, "")
	his := f.book(t, ben, channel, "2026-12-14T22:00:00Z")
	if got := until(t, bens, func(e sse) bool { return e.kind != "" }); !about("recording", his)(got) {
		t.Errorf("Ben's first event: %+v", got)
	}
}

// A body or HEAD gets no channel.
func TestEventChannelOddRequests(t *testing.T) {
	f := newFixture(t, nil)
	wantProblem(t, f.do("GET", "/api/v1/events", f.admin, "{}"), http.StatusBadRequest, string(codeInvalidRequest))
	if rec := f.do("HEAD", "/api/v1/events", f.admin, ""); rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Errorf("HEAD: %d %q", rec.Code, rec.Body)
	}
	if n := f.srv.channels.n; n != 0 {
		t.Errorf("%d channels open", n)
	}
}

// A revoked device's channel ends at once.
func TestEventChannelRevoked(t *testing.T) {
	f := newFixture(t, nil)
	d, token := f.pair(t, "Ada")
	events := f.listen(t, token, "")
	until(t, events, func(e sse) bool { return e.kind == "reset" })
	if rec := f.do("DELETE", "/api/v1/devices/"+d.ID, f.admin, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	ended(t, events)
}

func TestEventChannelLimit(t *testing.T) {
	f := newFixture(t, nil)
	f.srv.channels.n = MaxChannels
	wantProblem(t, f.do("GET", "/api/v1/events", f.admin, ""), http.StatusConflict, "limit_reached")
}

// With a playlist go its series, and recordings lose their channel: everybody
// loads the lists again.
func TestEventChannelPlaylistGone(t *testing.T) {
	f := newFixture(t, nil)
	playlist, _, _ := f.withChannels(t)
	events := f.listen(t, f.admin, "")
	until(t, events, func(e sse) bool { return e.kind == "reset" })
	if rec := f.do("DELETE", "/api/v1/playlists/"+playlist, f.admin, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if e := until(t, events, func(sse) bool { return true }); e.kind != "reset" {
		t.Errorf("%+v", e)
	}
}
