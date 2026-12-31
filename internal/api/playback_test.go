package api

import (
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/recorder"
	"github.com/ralph/fibre-recorder/internal/scheduler"
)

// withMedia books a recording and makes it look recorded: the scheduler
// doesn't run here. files go into its folder.
func (f *fixture) withMedia(t *testing.T, channel string, state scheduler.State, outcome recorder.Outcome, files map[string]string) (id string) {
	t.Helper()
	rec := f.do("POST", "/api/v1/recordings", f.admin, `{"channel_id":"`+channel+`","now":true,"duration_seconds":60}`)
	id = decode[recordingResp](t, rec.Body.String()).ID
	if rec.Code != http.StatusCreated {
		t.Fatal(rec.Body)
	}
	dir := "2026/One [" + id[len(id)-8:] + "]"
	status := (&scheduler.Recording{State: state, Outcome: outcome}).Status()
	if _, err := f.db.Exec(`UPDATE recordings SET state = ?, outcome = ?, status = ?, dir = ? WHERE id = ?`, string(state), string(outcome), string(status), dir, id); err != nil {
		t.Fatal(err)
	}
	for name, text := range files {
		path := filepath.Join(f.cfg.Paths.Recordings, dir, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(text), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

type playbackResp struct {
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expires_at"`
	Format    string    `json:"format"`
	Live      bool      `json:"live"`
	Position  *float64  `json:"position_seconds"`
}

func (f *fixture) play(t *testing.T, id, token string) playbackResp {
	t.Helper()
	rec := f.do("POST", "/api/v1/recordings/"+id+"/playback", token, "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	return decode[playbackResp](t, rec.Body.String())
}

func TestPlayback(t *testing.T) {
	f := newFixture(t, nil)
	_, one, two := f.withChannels(t)
	list := "#EXTM3U\n#EXTINF:6,\n001/seg-00000.m4s\n"
	running := f.withMedia(t, one, scheduler.StateRecording, "", map[string]string{"runs/live.m3u8": list, "runs/001/seg-00000.m4s": "0123456789"})
	p := f.play(t, running, f.admin)
	base, ok := strings.CutSuffix(p.URL, "index.m3u8")
	if !ok || !strings.HasPrefix(base, "/media/s/") || !p.Live || p.Format != "hls" || !p.ExpiresAt.Equal(t0.Add(6*time.Hour)) {
		t.Fatalf("%+v", p)
	}

	// Without a token, as players do it.
	rec := f.do("GET", p.URL, "", "")
	if h := rec.Header(); rec.Code != http.StatusOK || rec.Body.String() != list || h.Get("Content-Type") != "application/vnd.apple.mpegurl" || h.Get("Cache-Control") != "no-store" {
		t.Errorf("%d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	rec = f.do("GET", p.URL, "", "", header("Accept-Encoding", "br, gzip;q=0.5"))
	z, err := gzip.NewReader(rec.Body)
	if err != nil || rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatal(err, rec.Header())
	}
	if b, err := io.ReadAll(z); err != nil || string(b) != list {
		t.Errorf("%q, %v", b, err)
	}
	if rec = f.do("GET", p.URL, "", "", header("Accept-Encoding", "gzip;q=0, identity")); rec.Body.String() != list {
		t.Errorf("%q", rec.Body)
	}
	rec = f.do("GET", base+"001/seg-00000.m4s", "", "", header("Range", "bytes=2-4"))
	if h := rec.Header(); rec.Code != http.StatusPartialContent || rec.Body.String() != "234" || h.Get("Content-Range") != "bytes 2-4/10" || h.Get("Content-Type") != "video/mp4" {
		t.Errorf("%d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	for range 20 { // a player that tries again and again isn't an attack
		wantProblem(t, f.do("GET", base+"nope.mp4", "", ""), http.StatusNotFound, "not_found")
		wantProblem(t, f.do("GET", "/media/s/nope/index.m3u8", "", ""), http.StatusNotFound, "not_found")
	}
	wantProblem(t, f.do("GET", p.URL, "", "", from("203.0.113.7:50000")), http.StatusForbidden, "public_address_refused")

	finished := f.withMedia(t, two, scheduler.StateDone, recorder.Completed, map[string]string{"index.m3u8": "index", "recording.mp4": "video", "thumbnail.jpg": "picture",
		"master.m3u8": "master", "subtitles.de.m3u8": "list", "recording.de.vtt": "WEBVTT"})
	if p = f.play(t, finished, f.admin); p.Live {
		t.Errorf("%+v", p)
	}
	files, ok := strings.CutSuffix(p.URL, "master.m3u8")
	if !ok {
		t.Errorf("%+v", p)
	}
	for name, want := range map[string]string{
		"master.m3u8": "application/vnd.apple.mpegurl master", "index.m3u8": "application/vnd.apple.mpegurl index", "subtitles.de.m3u8": "application/vnd.apple.mpegurl list",
		"recording.de.vtt": "text/vtt; charset=utf-8 WEBVTT", "recording.mp4": "video/mp4 video",
	} {
		if rec = f.do("GET", files+name, "", ""); rec.Code != http.StatusOK || rec.Header().Get("Content-Type")+" "+rec.Body.String() != want {
			t.Errorf("%s: %d %v %s", name, rec.Code, rec.Header(), rec.Body)
		}
	}
	rec = f.do("GET", "/api/v1/recordings/"+finished+"/thumbnail", f.admin, "")
	if rec.Code != http.StatusOK || rec.Body.String() != "picture" || rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Errorf("%d %v %s", rec.Code, rec.Header(), rec.Body)
	}

	// Deleting it ends its sessions.
	if rec = f.do("DELETE", "/api/v1/recordings/"+finished, f.admin, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	wantProblem(t, f.do("GET", p.URL, "", ""), http.StatusNotFound, "not_found")
	if _, secret, _ := strings.Cut(strings.TrimSuffix(base, "/"), "/s/"); secret == "" || strings.Contains(f.logs.String(), secret) {
		t.Error("the log has a session's token")
	}
}

// Playing goes on where the same person left it, on any of their devices.
func TestPosition(t *testing.T) {
	f := newFixture(t, nil)
	_, one, _ := f.withChannels(t)
	id := f.withMedia(t, one, scheduler.StateDone, recorder.Completed, map[string]string{"index.m3u8": "index"})
	_, tv := f.pair(t, "Anna")
	_, phone := f.pair(t, "Ben")
	path := "/api/v1/recordings/" + id + "/position"
	at := func(token string) float64 {
		t.Helper()
		p := f.play(t, id, token).Position
		if p == nil {
			t.Fatal("no position_seconds")
		}
		return *p
	}
	if got := at(tv); got != 0 {
		t.Errorf("not watched yet: %v", got)
	}
	if rec := f.do("PUT", path, tv, `{"seconds":754.25}`); rec.Code != http.StatusNoContent {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if a, b := at(tv), at(phone); a != 754.25 || b != 0 {
		t.Errorf("Anna %v, Ben %v", a, b)
	}
	if rec := f.do("PUT", path, tv, `{"seconds":0}`); rec.Code != http.StatusNoContent || at(tv) != 0 {
		t.Errorf("%d %s, %v", rec.Code, rec.Body, at(tv))
	}
	for _, body := range []string{`{}`, `{"seconds":-1}`, `{"seconds":-1e-10}`, `{"seconds":1e300}`, `{"seconds":"1"}`, `{"seconds":1,"at":2}`} {
		wantProblem(t, f.do("PUT", path, tv, body), http.StatusBadRequest, "invalid_request")
	}
	wantProblem(t, f.do("PUT", "/api/v1/recordings/nope/position", tv, `{"seconds":1}`), http.StatusNotFound, "not_found")
	wantProblem(t, f.do("PUT", path, "", `{"seconds":1}`), http.StatusUnauthorized, "unauthorized")
}

func TestNothingToPlay(t *testing.T) {
	f := newFixture(t, nil)
	f.cfg.Recording.MaxConcurrent = 10
	_, one, _ := f.withChannels(t)
	for _, c := range []struct {
		state   scheduler.State
		outcome recorder.Outcome
		files   map[string]string
	}{
		{scheduler.StateScheduled, "", nil}, {scheduler.StateRecording, "", nil},
		{scheduler.StateDone, recorder.Failed, nil}, {scheduler.StateDone, scheduler.Cancelled, nil},
		{scheduler.StateDeleting, recorder.Completed, map[string]string{"index.m3u8": "index"}},
	} {
		id := f.withMedia(t, one, c.state, c.outcome, c.files)
		wantProblem(t, f.do("POST", "/api/v1/recordings/"+id+"/playback", f.admin, ""), http.StatusConflict, "invalid_state")
		wantProblem(t, f.do("GET", "/api/v1/recordings/"+id+"/thumbnail", f.admin, ""), http.StatusNotFound, "not_found")
	}
	for _, r := range [][2]string{{"POST", "/playback"}, {"GET", "/thumbnail"}} {
		wantProblem(t, f.do(r[0], "/api/v1/recordings/nope"+r[1], f.admin, ""), http.StatusNotFound, "not_found")
		wantProblem(t, f.do(r[0], "/api/v1/recordings/nope"+r[1], "", ""), http.StatusUnauthorized, "unauthorized")
	}
}

// A device that is revoked can't go on watching.
func TestRevokedDeviceStopsWatching(t *testing.T) {
	f := newFixture(t, nil)
	_, one, _ := f.withChannels(t)
	id := f.withMedia(t, one, scheduler.StateDone, recorder.Completed, map[string]string{"index.m3u8": "index"})
	d, token := f.pair(t, "Ada")
	phone, admin := f.play(t, id, token).URL, f.play(t, id, f.admin).URL
	if rec := f.do("DELETE", "/api/v1/devices/"+d.ID, f.admin, ""); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Body)
	}
	wantProblem(t, f.do("GET", phone, "", ""), http.StatusNotFound, "not_found")
	if rec := f.do("GET", admin, "", ""); rec.Code != http.StatusOK {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}

// Revoking a device also frees a connection on which it has stopped reading.
func TestRevokedWhileSending(t *testing.T) {
	f := newFixture(t, nil)
	_, one, _ := f.withChannels(t)
	id := f.withMedia(t, one, scheduler.StateDone, recorder.Completed, map[string]string{"index.m3u8": "index", "recording.mp4": strings.Repeat("x", 64<<20)})
	d, token := f.pair(t, "Ada")
	url := strings.Replace(f.play(t, id, token).URL, "index.m3u8", "recording.mp4", 1)
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		f.h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL + url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatal(resp.Status)
	}
	time.Sleep(200 * time.Millisecond) // until it can't send any more
	if rec := f.do("DELETE", "/api/v1/devices/"+d.ID, f.admin, ""); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Body)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("it still waits for the client")
		resp.Body.Close()
	}
}
