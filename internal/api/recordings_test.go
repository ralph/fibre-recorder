package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fibre-recorder/internal/config"
	"fibre-recorder/internal/recorder"
	"fibre-recorder/internal/scheduler"
)

type recordingResp struct {
	ID              string         `json:"id"`
	Title           string         `json:"title"`
	Status          string         `json:"status"`
	Phase           string         `json:"phase"`
	Actions         []string       `json:"actions"`
	VideoFile       *videoFileJSON `json:"video_file"`
	ChannelID       string         `json:"channel_id"`
	Programme       map[string]any `json:"programme"`
	FollowGuide     bool           `json:"follow_guide"`
	EffectiveStart  time.Time      `json:"effective_start"`
	EffectiveEnd    time.Time      `json:"effective_end"`
	PaddingBefore   int            `json:"padding_before_seconds"`
	DurationSeconds float64        `json:"duration_seconds"`
	Parts           []any          `json:"parts"`
	Events          []struct {
		Kind   string         `json:"kind"`
		Detail map[string]any `json:"detail"`
	} `json:"events"`
}

// withChannels adds a playlist with two channels and a guide, and returns
// its id and theirs.
func (f *fixture) withChannels(t *testing.T) (playlist, one, two string) {
	t.Helper()
	f.net[testPlaylistURL] = "#EXTM3U url-tvg=\"" + testGuideURL + "\"\n#EXTINF:-1 tvg-id=\"one.example\",One\nhttp://iptv.example.invalid/live/u/hunter2/1.ts\n" +
		"#EXTINF:-1,Two\nhttp://iptv.example.invalid/live/u/hunter2/2.ts\n"
	f.net[testGuideURL] = `<tv><programme start="` + t0.Add(time.Hour).Format("20060102150405 -0700") + `" stop="` + t0.Add(2*time.Hour).Format("20060102150405 -0700") +
		`" channel="one.example"><title>News</title><desc>Today.</desc><category>Info</category></programme></tv>`
	rec := f.do("POST", "/api/v1/playlists", f.admin, `{"name":"Home","url":"`+testPlaylistURL+`"}`)
	playlist = decode[playlistResp](t, rec.Body.String()).ID
	f.refresh(t, playlist)
	channels := decode[pageJSON[struct{ ID string }]](t, f.do("GET", "/api/v1/channels", f.admin, "").Body.String())
	if len(channels.Items) != 2 {
		t.Fatalf("%+v", channels)
	}
	return playlist, channels.Items[0].ID, channels.Items[1].ID
}

func TestRecordingLifecycle(t *testing.T) {
	f := newFixture(t, nil)
	playlist, one, two := f.withChannels(t)

	body := `{"channel_id":"` + one + `","programme":{"start":"2026-12-13T22:00:00+01:00","title":"News"},"padding_before_seconds":60}`
	rec := f.do("POST", "/api/v1/recordings", f.admin, body, header("Idempotency-Key", "k1"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	r := decode[recordingResp](t, rec.Body.String())
	if rec.Header().Get("Location") != "/api/v1/recordings/"+r.ID || r.Title != "News" || r.Status != "scheduled" || r.Programme["category"] != "Info" || r.Programme["description"] != "Today." ||
		!r.FollowGuide || r.PaddingBefore != 60 || !r.EffectiveStart.Equal(t0.Add(59*time.Minute)) || !r.EffectiveEnd.Equal(t0.Add(130*time.Minute)) {
		t.Errorf("%s", rec.Body)
	}
	// The same in other words is the same.
	body = `{"programme":{"title":"News","start":"2026-12-13T21:00:00Z"},"padding_before_seconds":60,"channel_id":"` + one + `"}`
	if rec := f.do("POST", "/api/v1/recordings", f.admin, body, header("Idempotency-Key", "k1")); rec.Code != http.StatusOK ||
		decode[recordingResp](t, rec.Body.String()).ID != r.ID {
		t.Errorf("again: %d %s", rec.Code, rec.Body)
	}
	wantProblem(t, f.do("POST", "/api/v1/recordings", f.admin, `{"channel_id":"`+two+`","now":true}`, header("Idempotency-Key", "k1")), http.StatusConflict, "idempotency_key_reused")

	// No room for a third one.
	second := f.do("POST", "/api/v1/recordings", f.admin, `{"channel_id":"`+two+`","now":true,"duration_seconds":7200,"title":"Second"}`)
	if second.Code != http.StatusCreated {
		t.Fatalf("%d %s", second.Code, second.Body)
	}
	rec = f.do("POST", "/api/v1/recordings", f.admin, `{"channel_id":"`+two+`","start_at":"2026-12-13T21:10:00Z","end_at":"2026-12-13T21:20:00Z"}`)
	wantProblem(t, rec, http.StatusConflict, "conflict")
	conflict := decode[struct {
		Recordings []recordingResp `json:"recordings"`
	}](t, rec.Body.String())
	if len(conflict.Recordings) != 2 || conflict.Recordings[0].Title != "Second" || conflict.Recordings[1].ID != r.ID || !conflict.Recordings[1].EffectiveEnd.Equal(r.EffectiveEnd) {
		t.Errorf("%s", rec.Body)
	}

	// The playlist is needed.
	rec = f.do("DELETE", "/api/v1/playlists/"+playlist, f.admin, "")
	wantProblem(t, rec, http.StatusConflict, "playlist_in_use")
	if used := decode[struct{ Recordings []string }](t, rec.Body.String()); len(used.Recordings) != 2 || used.Recordings[0] != r.ID {
		t.Errorf("%s", rec.Body)
	}

	rec = f.do("PATCH", "/api/v1/recordings/"+r.ID, f.admin, `{"title":"Late news","end_at":"2026-12-13T22:30:00Z"}`)
	if p := decode[recordingResp](t, rec.Body.String()); rec.Code != http.StatusOK || p.Title != "Late news" || p.FollowGuide || !p.EffectiveEnd.Equal(t0.Add(160*time.Minute)) {
		t.Errorf("patch: %d %s", rec.Code, rec.Body)
	}
	rec = f.do("GET", "/api/v1/recordings/"+r.ID, f.admin, "")
	if d := decode[recordingResp](t, rec.Body.String()); rec.Code != http.StatusOK || d.Parts == nil || len(d.Events) != 2 || d.Events[0].Kind != "scheduled" || d.Events[1].Kind != "changed" || d.Events[1].Detail["end"] != "2026-12-13T22:30:00Z" {
		t.Errorf("get: %d %s", rec.Code, rec.Body)
	}

	page := decode[pageJSON[recordingResp]](t, f.do("GET", "/api/v1/recordings?limit=1", f.admin, "").Body.String())
	if len(page.Items) != 1 || page.Items[0].ID != r.ID || page.NextCursor == "" {
		t.Errorf("%+v", page)
	}
	page = decode[pageJSON[recordingResp]](t, f.do("GET", "/api/v1/recordings?limit=1&cursor="+page.NextCursor, f.admin, "").Body.String())
	if len(page.Items) != 1 || page.Items[0].Title != "Second" || page.NextCursor != "" {
		t.Errorf("%+v", page)
	}
	for query, want := range map[string]int{"?channel=" + one: 1, "?status=scheduled": 2, "?status=completed&status=failed": 0, "?status=completed&status=scheduled&channel=" + two: 1} {
		if page := decode[pageJSON[recordingResp]](t, f.do("GET", "/api/v1/recordings"+query, f.admin, "").Body.String()); len(page.Items) != want {
			t.Errorf("%s: %d, want %d", query, len(page.Items), want)
		}
	}

	for range 2 {
		rec = f.do("POST", "/api/v1/recordings/"+r.ID+"/cancel", f.admin, "")
		if c := decode[recordingResp](t, rec.Body.String()); rec.Code != http.StatusOK || c.Status != "cancelled" {
			t.Errorf("cancel: %d %s", rec.Code, rec.Body)
		}
	}
	wantProblem(t, f.do("PATCH", "/api/v1/recordings/"+r.ID, f.admin, `{"title":"x"}`), http.StatusConflict, "invalid_state")
	if rec := f.do("DELETE", "/api/v1/recordings/"+r.ID, f.admin, ""); rec.Code != http.StatusNoContent {
		t.Errorf("delete: %d %s", rec.Code, rec.Body)
	}
	wantProblem(t, f.do("GET", "/api/v1/recordings/"+r.ID, f.admin, ""), http.StatusNotFound, "not_found")
	if strings.Contains(f.logs.String(), "hunter2") {
		t.Error("the log leaks")
	}
}

func TestRecordingErrors(t *testing.T) {
	f := newFixture(t, nil)
	_, one, _ := f.withChannels(t)
	for body, want := range map[string]int{
		`{}`:                               http.StatusNotFound,
		`{"channel_id":"nope","now":true}`: http.StatusNotFound,
		`{"channel_id":"` + one + `"}`:     http.StatusBadRequest,
		`{"channel_id":"` + one + `","now":true,"extra":1}`:                                         http.StatusBadRequest,
		`{"channel_id":"` + one + `","start_at":"tomorrow"}`:                                        http.StatusBadRequest,
		`{"channel_id":"` + one + `","now":true,"duration_seconds":0}`:                              http.StatusBadRequest,
		`{"channel_id":"` + one + `","now":true,"duration_seconds":9223372036854775807}`:            http.StatusBadRequest,
		`{"channel_id":"` + one + `","now":true,"padding_after_seconds":-4611686018427387}`:         http.StatusBadRequest,
		`{"channel_id":"` + one + `","programme":{"start":"2026-12-13T21:00:00Z","title":"Other"}}`: http.StatusNotFound,
	} {
		code := map[int]string{http.StatusNotFound: "not_found", http.StatusBadRequest: "invalid_request"}[want]
		wantProblem(t, f.do("POST", "/api/v1/recordings", f.admin, body), want, code)
	}
	for _, r := range [][2]string{{"GET", ""}, {"PATCH", ""}, {"DELETE", ""}, {"POST", "/cancel"}} {
		wantProblem(t, f.do(r[0], "/api/v1/recordings/nope"+r[1], f.admin, `{}`), http.StatusNotFound, "not_found")
		wantProblem(t, f.do(r[0], "/api/v1/recordings/nope"+r[1], "", `{}`), http.StatusUnauthorized, "unauthorized")
	}
	wantProblem(t, f.do("GET", "/api/v1/recordings?status=gone", f.admin, ""), http.StatusBadRequest, "invalid_request")
	if got := f.do("GET", "/api/v1/recordings", f.admin, "").Body.String(); !json.Valid([]byte(got)) || !strings.Contains(got, `"items":[]`) {
		t.Errorf("%s", got)
	}
}

// What a client has to know about the state of a recording.
func TestRecordingStates(t *testing.T) {
	f := newFixture(t, nil)
	f.cfg.Recording.MaxConcurrent = 10
	_, one, _ := f.withChannels(t)
	for _, c := range []struct {
		state                             scheduler.State
		outcome                           recorder.Outcome
		reason, parts                     string
		status, phase, actions, file, why string
	}{
		{scheduler.StateWaiting, "", "", "[]", "scheduled", "waiting", "edit cancel delete play", "", ""},
		{scheduler.StateRecording, "", "", "[]", "recording", "connecting", "extend cancel play", "", ""},
		{scheduler.StateEnding, "", "", "[]", "finalizing", "", "delete play", "", ""},
		{scheduler.StateJoining, recorder.Partial, "", "[]", "finalizing", "", "delete play", "making", ""},
		{scheduler.StatePending, recorder.Partial, "no_space", "[]", "partial", "", "delete play", "waiting", "no_space"},
		{scheduler.StateTidying, recorder.Completed, "", "[{}]", "completed", "", "delete play", "ready", ""},
		{scheduler.StateDone, recorder.Failed, "", "[]", "failed", "", "delete", "", ""},
	} {
		id := f.withMedia(t, one, c.state, c.outcome, nil)
		if _, err := f.db.Exec(`UPDATE recordings SET tracks = '[{}]', parts = ?, pending_reason = ? WHERE id = ?`, c.parts, c.reason, id); err != nil {
			t.Fatal(err)
		}
		page := decode[pageJSON[recordingResp]](t, f.do("GET", "/api/v1/recordings", f.admin, "").Body.String())
		for _, r := range []recordingResp{page.Items[len(page.Items)-1], decode[recordingResp](t, f.do("GET", "/api/v1/recordings/"+id, f.admin, "").Body.String())} {
			file := videoFileJSON{}
			if r.VideoFile != nil {
				file = *r.VideoFile
			}
			if r.Status != c.status || r.Phase != c.phase || strings.Join(r.Actions, " ") != c.actions || string(file.State) != c.file || file.Reason != c.why {
				t.Errorf("%s: %+v, %+v", c.state, r, file)
			}
		}
	}
}

// If its files can't be deleted, a recording says that it's being deleted.
func TestDeleteLater(t *testing.T) {
	f := newFixture(t, nil)
	_, one, _ := f.withChannels(t)
	id := f.withMedia(t, one, scheduler.StateDone, recorder.Completed, nil)
	// Not its folder: it's not touched.
	if _, err := f.db.Exec(`UPDATE recordings SET dir = '2026/other' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	rec := f.do("DELETE", "/api/v1/recordings/"+id, f.admin, "")
	if r := decode[recordingResp](t, rec.Body.String()); rec.Code != http.StatusAccepted || r.Status != "deleting" || r.Actions == nil || len(r.Actions) != 0 {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if page := decode[pageJSON[recordingResp]](t, f.do("GET", "/api/v1/recordings?status=deleting", f.admin, "").Body.String()); len(page.Items) != 1 {
		t.Errorf("%+v", page)
	}
}

// With separate, others' recordings don't exist, whatever is asked.
func TestSeparate(t *testing.T) {
	f := newFixture(t, func(c *config.Config) { c.Recording.Separate = true; c.Recording.MaxConcurrent = 1 })
	ada, ben := f.pair(t, "Ada"), f.pair(t, "Ben")
	f.net[testPlaylistURL] = "#EXTM3U\n#EXTINF:-1,One\nhttp://iptv.example.invalid/1\n"
	list := ""
	for _, who := range []string{ada, ben} {
		list = decode[struct{ ID string }](t, f.do("POST", "/api/v1/playlists", who, `{"name":"Home","url":"`+testPlaylistURL+`"}`).Body.String()).ID
	}
	f.refresh(t, list)
	type page struct{ Items []struct{ ID string } }
	channel := decode[page](t, f.do("GET", "/api/v1/channels", ada, "").Body.String()).Items[0].ID
	book := func(who, start, end string) *httptest.ResponseRecorder {
		return f.do("POST", "/api/v1/recordings", who, `{"channel_id":"`+channel+`","title":"Secret","start_at":"`+start+`","end_at":"`+end+`"}`)
	}
	rec := book(ada, "2026-12-14T10:00:00Z", "2026-12-14T11:00:00Z")
	if rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	type recording struct {
		ID     string
		Mine   bool
		People []struct{ Name string }
	}
	r := decode[recording](t, rec.Body.String())
	if !r.Mine || len(r.People) != 1 || r.People[0].Name != "Ada" {
		t.Errorf("%+v", r)
	}
	path := "/api/v1/recordings/" + r.ID
	for _, c := range [][2]string{{"GET", path}, {"PATCH", path}, {"DELETE", path}, {"POST", path + "/cancel"}, {"GET", path + "/thumbnail"}, {"POST", path + "/playback"}} {
		body := ""
		if c[0] == "PATCH" {
			body = `{"title":"x"}`
		}
		mine, none := f.do(c[0], c[1], ben, body), f.do(c[0], strings.Replace(c[1], r.ID, "nothing", 1), ben, body)
		if mine.Body.String() != none.Body.String() {
			t.Errorf("%s %s tells them apart: %s, %s", c[0], c[1], mine.Body, none.Body)
		}
		wantProblem(t, mine, http.StatusNotFound, "not_found")
	}
	for query, want := range map[string]int{"": 0, "?mine=true": 0, "?status=scheduled": 0, "?channel=" + channel: 0} {
		if got := decode[page](t, f.do("GET", "/api/v1/recordings"+query, ben, "").Body.String()).Items; len(got) != want {
			t.Errorf("%q: %v", query, got)
		}
	}
	wantProblem(t, f.do("GET", "/api/v1/recordings?mine=1", ben, ""), http.StatusBadRequest, "invalid_request")
	rec = book(ben, "2026-12-14T10:30:00Z", "2026-12-14T11:30:00Z")
	if body := rec.Body.String(); strings.Contains(body, "Secret") || strings.Contains(body, r.ID) || !strings.Contains(body, `"others":1`) || !strings.Contains(body, `"recordings":[]`) {
		t.Errorf("the conflict: %s", body)
	}
	wantProblem(t, rec, http.StatusConflict, "conflict")

	f.cfg.Recording.Separate = false
	if got := decode[recording](t, f.do("GET", path, ben, "").Body.String()); got.ID != r.ID || got.Mine || len(got.People) != 1 {
		t.Errorf("shared: %+v", got)
	}
	if got := decode[page](t, f.do("GET", "/api/v1/recordings?mine=true", ben, "").Body.String()).Items; len(got) != 0 {
		t.Errorf("not Ben's: %v", got)
	}
	if rec := f.do("DELETE", path, ben, ""); rec.Code != http.StatusNoContent {
		t.Errorf("shared: %d %s", rec.Code, rec.Body)
	}
}
