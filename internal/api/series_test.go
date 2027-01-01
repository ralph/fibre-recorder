package api

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/config"
)

type seriesResp struct {
	seriesJSON
	Showings   []showingJSON `json:"showings"`
	GuideUntil time.Time     `json:"guide_until"`
}

// withSeries adds a playlist with a channel whose guide has a show, for each
// of who, and returns the channel's id.
func (f *fixture) withSeries(t *testing.T, who ...string) string {
	t.Helper()
	f.net[testPlaylistURL] = "#EXTM3U url-tvg=\"" + testGuideURL + "\"\n#EXTINF:-1 tvg-id=\"one.example\",One\nhttp://iptv.example.invalid/live/u/hunter2/1.ts\n"
	guide := "<tv>"
	for _, p := range [][2]string{{"1", "1"}, {"3", "2"}, {"5", "1"}} { // hours from now, episode
		start := t0.Add(time.Duration(p[0][0]-'0') * time.Hour)
		guide += `<programme start="` + start.Format("20060102150405 -0700") + `" stop="` + start.Add(time.Hour).Format("20060102150405 -0700") +
			`" channel="one.example"><title>Sitcom</title><sub-title>Part ` + p[1] + `</sub-title><episode-num system="onscreen">S01E0` + p[1] + `</episode-num></programme>`
	}
	f.net[testGuideURL] = guide + "</tv>"
	for _, token := range who {
		f.refresh(t, decode[playlistResp](t, f.do("POST", "/api/v1/playlists", token, `{"name":"Home","url":"`+testPlaylistURL+`"}`).Body.String()).ID)
	}
	channels := decode[pageJSON[struct{ ID string }]](t, f.do("GET", "/api/v1/channels", who[0], "").Body.String())
	if len(channels.Items) != 1 {
		t.Fatalf("%+v", channels)
	}
	return channels.Items[0].ID
}

const sitcomAt21 = `"programme":{"start":"2026-12-13T21:00:00Z","title":"Sitcom"},"time_zone":"UTC"`

func TestSeriesLifecycle(t *testing.T) {
	f := newFixture(t, nil)
	channel := f.withSeries(t, f.admin)
	body := `{"channel_id":"` + channel + `",` + sitcomAt21 + `}`
	rec := f.do("POST", "/api/v1/series", f.admin, body)
	r := decode[seriesResp](t, rec.Body.String())
	if rec.Code != http.StatusCreated || rec.Header().Get("Location") != "/api/v1/series/"+r.ID || r.Title != "Sitcom" || r.ChannelName != "One" || r.Time != nil || r.TimeZone != "UTC" ||
		r.PaddingAfter != nil || !r.Mine || len(r.People) != 1 || r.Scheduled != 2 || !r.NextStart.Equal(t0.Add(time.Hour)) {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if rec := f.do("POST", "/api/v1/series", f.admin, body); rec.Code != http.StatusOK || decode[seriesResp](t, rec.Body.String()).ID != r.ID {
		t.Errorf("again: %d %s", rec.Code, rec.Body)
	}
	path := "/api/v1/series/" + r.ID
	// showings is what is ahead: "21:00 record|…".
	showings := func() string {
		t.Helper()
		rec := f.do("GET", path, f.admin, "")
		one := decode[seriesResp](t, rec.Body.String())
		if rec.Code != http.StatusOK || !one.GuideUntil.Equal(t0.Add(6*time.Hour)) {
			t.Errorf("%d %s", rec.Code, rec.Body)
		}
		var out []string
		for _, s := range one.Showings {
			if (s.RecordingID != "") != (s.Reason == "record") || (s.Reason == "repeat") == s.RepeatOf.IsZero() || !strings.HasPrefix(s.Subtitle, "Part ") || s.Title != "Sitcom" {
				t.Errorf("%+v", s)
			}
			out = append(out, s.Start.UTC().Format("15:04")+" "+string(s.Reason))
		}
		return strings.Join(out, "|")
	}
	if got := showings(); got != "21:00 record|23:00 record|01:00 repeat" {
		t.Error(got)
	}

	// Its recordings say so.
	type booked struct {
		ID     string
		Series []seriesOfJSON
	}
	recordings := func() []booked {
		return decode[pageJSON[booked]](t, f.do("GET", "/api/v1/recordings?status=scheduled", f.admin, "").Body.String()).Items
	}
	if all := recordings(); len(all) != 2 || !slices.Equal(all[0].Series, []seriesOfJSON{{r.ID, "Sitcom"}}) {
		t.Errorf("%+v", all)
	}

	// Single showings.
	for _, c := range []struct{ body, want string }{
		{`{"start":"2026-12-13T23:00:00Z","title":"Sitcom","record":false}`, "21:00 record|23:00 skipped|01:00 repeat"},
		{`{"start":"2026-12-14T01:00:00Z","title":"Sitcom","record":true}`, "21:00 record|23:00 skipped|01:00 record"},
	} {
		if rec := f.do("PUT", path+"/showings", f.admin, c.body); rec.Code != http.StatusNoContent {
			t.Errorf("%s: %d %s", c.body, rec.Code, rec.Body)
		}
		if got := showings(); got != c.want {
			t.Errorf("%s: %s, want %s", c.body, got, c.want)
		}
	}

	// Changes: a time, what else there is, and any time again.
	rec = f.do("PATCH", path, f.admin, `{"title":"Mine","time":{"at":"21:10","days":["sun","mon"]},"padding_after_seconds":300}`)
	if p := decode[seriesResp](t, rec.Body.String()); rec.Code != http.StatusOK || p.Title != "Mine" || p.Time == nil || p.Time.At != "21:10" || !slices.Equal(p.Time.Days, []string{"sun", "mon"}) ||
		p.PaddingAfter == nil || *p.PaddingAfter != 300 {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	rec = f.do("PATCH", path, f.admin, `{"repeats":true}`)
	if p := decode[seriesResp](t, rec.Body.String()); p.Time == nil || p.Time.At != "21:10" || !p.Repeats {
		t.Errorf("the time is gone: %s", rec.Body)
	}
	rec = f.do("PATCH", path, f.admin, `{"time":null}`)
	if p := decode[seriesResp](t, rec.Body.String()); rec.Code != http.StatusOK || p.Time != nil {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}

	page := decode[pageJSON[seriesResp]](t, f.do("GET", "/api/v1/series?limit=1", f.admin, "").Body.String())
	if len(page.Items) != 1 || page.Items[0].ID != r.ID || page.NextCursor != "" {
		t.Errorf("%+v", page)
	}

	// Ended: what was booked by hand stays.
	if rec := f.do("DELETE", path, f.admin, ""); rec.Code != http.StatusNoContent {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if all := recordings(); len(all) != 1 || all[0].Series == nil || len(all[0].Series) != 0 {
		t.Errorf("%+v", all)
	}
	wantProblem(t, f.do("GET", path, f.admin, ""), http.StatusNotFound, "not_found")
}

func TestSeriesErrors(t *testing.T) {
	f := newFixture(t, func(c *config.Config) { c.Recording.MaxConcurrent = 1 })
	channel := f.withSeries(t, f.admin)
	in := func(more string) string { return `{"channel_id":"` + channel + `",` + sitcomAt21 + more + `}` }
	for body, want := range map[string]int{
		`{}`: http.StatusBadRequest,
		`{"channel_id":"` + channel + `","programme":{"start":"2026-12-13T21:00:00Z","title":"Sitcom"}}`:                   http.StatusBadRequest,
		`{"channel_id":"nope",` + sitcomAt21 + `}`:                                                                         http.StatusNotFound,
		`{"channel_id":"` + channel + `","programme":{"start":"2026-12-13T21:30:00Z","title":"Sitcom"},"time_zone":"UTC"}`: http.StatusNotFound,
		in(`,"time":{"days":["sat"]}`):               http.StatusBadRequest,
		in(`,"time":{"at":"8:30"}`):                  http.StatusBadRequest,
		in(`,"time":{"at":"24:00"}`):                 http.StatusBadRequest,
		in(`,"time":{"at":"08:30","days":["Sat"]}`):  http.StatusBadRequest,
		in(`,"time":{"at":"08:30","until":"09:00"}`): http.StatusBadRequest,
		in(`,"family":true`):                         http.StatusBadRequest,
		in(`,"padding_after_seconds":7201`):          http.StatusBadRequest,
	} {
		code := map[int]string{http.StatusNotFound: "not_found", http.StatusBadRequest: "invalid_request"}[want]
		wantProblem(t, f.do("POST", "/api/v1/series", f.admin, body), want, code)
	}
	for _, r := range [][3]string{{"GET", ""}, {"PATCH", "", `{"title":"x"}`}, {"DELETE", ""}, {"PUT", "/showings", `{"start":"2026-12-13T21:00:00Z","title":"Sitcom","record":true}`}} {
		wantProblem(t, f.do(r[0], "/api/v1/series/nope"+r[1], f.admin, r[2]), http.StatusNotFound, "not_found")
		wantProblem(t, f.do(r[0], "/api/v1/series/nope"+r[1], "", r[2]), http.StatusUnauthorized, "unauthorized")
	}

	path := "/api/v1/series/" + decode[seriesResp](t, f.do("POST", "/api/v1/series", f.admin, in("")).Body.String()).ID
	for _, body := range []string{`{"title":""}`, `{"time":{"at":"x"}}`, `{"time":{"at":"08:30","until":"09:00"}}`, `{"time":"08:30"}`, `{"time_zone":"UTC"}`} {
		wantProblem(t, f.do("PATCH", path, f.admin, body), http.StatusBadRequest, "invalid_request")
	}
	for body, want := range map[string]int{
		`{"start":"2026-12-13T21:00:00Z","title":"Sitcom"}`:               http.StatusBadRequest, // record?
		`{"start":"2026-12-13T21:00:00Z","title":"News","record":true}`:   http.StatusBadRequest,
		`{"start":"2026-12-13T22:00:00Z","title":"Sitcom","record":true}`: http.StatusNotFound,
	} {
		code := map[int]string{http.StatusNotFound: "not_found", http.StatusBadRequest: "invalid_request"}[want]
		wantProblem(t, f.do("PUT", path+"/showings", f.admin, body), want, code)
	}
	// No room, as for any booking by hand.
	if rec := f.do("POST", "/api/v1/recordings", f.admin, `{"channel_id":"`+channel+`","title":"Film","start_at":"2026-12-14T00:30:00Z","end_at":"2026-12-14T02:30:00Z"}`); rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	wantProblem(t, f.do("PUT", path+"/showings", f.admin, `{"start":"2026-12-14T01:00:00Z","title":"Sitcom","record":true}`), http.StatusConflict, "conflict")
}

// With separate, others' series don't exist, whatever is asked, nor do they
// show on the event channel or at a recording.
func TestSeriesSeparate(t *testing.T) {
	f := newFixture(t, func(c *config.Config) { c.Recording.Separate = true })
	_, ada := f.pair(t, "Ada")
	_, ben := f.pair(t, "Ben")
	channel := f.withSeries(t, ada, ben)
	bens, adas := f.listen(t, ben, ""), f.listen(t, ada, "")
	until(t, bens, func(e sse) bool { return e.kind == "reset" })
	until(t, adas, func(e sse) bool { return e.kind == "reset" })

	r := decode[seriesResp](t, f.do("POST", "/api/v1/series", ada, `{"channel_id":"`+channel+`",`+sitcomAt21+`}`).Body.String())
	path := "/api/v1/series/" + r.ID
	for _, c := range [][3]string{{"GET", ""}, {"PATCH", "", `{"title":"x"}`}, {"DELETE", ""}, {"PUT", "/showings", `{"start":"2026-12-13T21:00:00Z","title":"Sitcom","record":false}`}} {
		theirs, none := f.do(c[0], path+c[1], ben, c[2]), f.do(c[0], "/api/v1/series/nothing"+c[1], ben, c[2])
		if theirs.Body.String() != none.Body.String() {
			t.Errorf("%s tells them apart: %s, %s", c[0], theirs.Body, none.Body)
		}
		wantProblem(t, theirs, http.StatusNotFound, "not_found")
	}
	if got := f.do("GET", "/api/v1/series", ben, "").Body.String(); !strings.Contains(got, `"items":[]`) {
		t.Errorf("%s", got)
	}

	// Ben books an episode himself: it says nothing of Ada's series.
	rec := f.do("POST", "/api/v1/recordings", ben, `{"channel_id":"`+channel+`","programme":{"start":"2026-12-13T21:00:00Z","title":"Sitcom"}}`)
	if !strings.Contains(rec.Body.String(), `"series":[]`) {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	id := decode[recordingResp](t, rec.Body.String()).ID
	if got := until(t, bens, func(e sse) bool { return e.kind != "" }); !about("recording", id)(got) || !strings.Contains(got.data, `"series":[]`) {
		t.Errorf("Ben's first event: %+v", got)
	}

	if e := until(t, adas, about("series", r.ID)); !strings.Contains(e.data, `"scheduled":2`) || !strings.Contains(e.data, `"next_start":"2026-12-13T21:00:00Z"`) {
		t.Errorf("%+v", e)
	}
	if rec := f.do("DELETE", path, ada, ""); rec.Code != http.StatusNoContent {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	until(t, adas, about("series_removed", r.ID))
}
