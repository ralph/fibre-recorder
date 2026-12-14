package api

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

const (
	testPlaylistURL = "http://iptv.example.invalid/get.php?username=u&password=hunter2"
	testGuideURL    = "http://iptv.example.invalid/xmltv.php?username=u&password=hunter2"
)

type pageJSON[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor"`
}

type playlistResp struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	URL            string `json:"url"`
	GuideURL       string `json:"guide_url"`
	GuideURLSource string `json:"guide_url_source"`
	Channels       int    `json:"channels"`
	Refresh        struct {
		Playlist, Guide struct {
			State       string `json:"state"`
			RefreshedAt string `json:"refreshed_at"`
			NextAt      string `json:"next_at"`
			Error       string `json:"error"`
		}
	} `json:"refresh"`
}

func TestPlaylistLifecycle(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	f.net[testPlaylistURL] = "#EXTM3U url-tvg=\"" + testGuideURL + "\"\n" +
		"#EXTINF:-1 tvg-id=\"one.example\" tvg-logo=\"https://img.example.invalid/1.png\" group-title=\"News\",One\nhttp://iptv.example.invalid/live/u/hunter2/1.ts\n" +
		"#EXTINF:-1,Two\nhttp://iptv.example.invalid/live/u/hunter2/2.ts\n"
	f.net[testGuideURL] = `<tv><programme start="` + t0.Format("20060102150405 -0700") + `" stop="` + t0.Add(time.Hour).Format("20060102150405 -0700") +
		`" channel="one.example"><title>News</title><desc>Today.</desc></programme></tv>`

	rec := f.do("POST", "/api/v1/playlists", f.admin, `{"name":"Home","url":"`+testPlaylistURL+`","client_ref":"tuner-1"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("add: %d %s", rec.Code, rec.Body)
	}
	p := decode[playlistResp](t, rec.Body.String())
	if p.URL != "http://iptv.example.invalid/•••" || rec.Header().Get("Location") != "/api/v1/playlists/"+p.ID {
		t.Errorf("add: %s %v", rec.Body, rec.Header())
	}

	// The same client_ref again updates.
	rec = f.do("POST", "/api/v1/playlists", f.admin, `{"name":"Home 2","url":"`+testPlaylistURL+`","client_ref":"tuner-1"}`)
	if rec.Code != http.StatusOK || decode[playlistResp](t, rec.Body.String()).ID != p.ID {
		t.Errorf("re-add: %d %s", rec.Code, rec.Body)
	}

	f.lib.RefreshPlaylist(ctx, p.ID)
	f.lib.RefreshGuide(ctx, p.ID)
	rec = f.do("GET", "/api/v1/playlists/"+p.ID, f.admin, "")
	p = decode[playlistResp](t, rec.Body.String())
	if p.Channels != 2 || p.GuideURL != "http://iptv.example.invalid/•••" || p.GuideURLSource != "playlist" || p.Refresh.Playlist.RefreshedAt == "" {
		t.Errorf("after refresh: %s", rec.Body)
	}

	rec = f.do("GET", "/api/v1/channels?playlist="+p.ID, f.admin, "")
	chans := decode[pageJSON[map[string]any]](t, rec.Body.String())
	if len(chans.Items) != 2 || chans.Items[0]["name"] != "One" || chans.Items[0]["group"] != "News" || chans.Items[0]["tvg_id"] != "one.example" {
		t.Fatalf("channels: %s", rec.Body)
	}
	one := chans.Items[0]["id"].(string)
	rec = f.do("GET", "/api/v1/channels/"+one, f.admin, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"logo":"https://img.example.invalid/1.png"`) {
		t.Errorf("channel: %d %s", rec.Code, rec.Body)
	}

	q := url.Values{"channel": {one}, "from": {t0.Format(time.RFC3339)}}
	rec = f.do("GET", "/api/v1/guide?"+q.Encode(), f.admin, "")
	guide := decode[pageJSON[map[string]any]](t, rec.Body.String())
	if len(guide.Items) != 1 || guide.Items[0]["title"] != "News" || guide.Items[0]["description"] != "Today." || guide.Items[0]["start"] != "2026-12-13T20:00:00Z" {
		t.Errorf("guide: %s", rec.Body)
	}
	rec = f.do("GET", "/api/v1/guide", f.admin, "") // default range starts now (t0)
	if len(decode[pageJSON[map[string]any]](t, rec.Body.String()).Items) != 1 {
		t.Errorf("default guide range: %s", rec.Body)
	}

	rec = f.do("PATCH", "/api/v1/playlists/"+p.ID, f.admin, `{"guide_url":"`+testGuideURL+`&x=1","connection_limit":1}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"guide_url_source":"client"`) || !strings.Contains(rec.Body.String(), `"connection_limit":1`) {
		t.Errorf("patch: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do("POST", "/api/v1/playlists/"+p.ID+"/refresh", f.admin, ""); rec.Code != http.StatusAccepted {
		t.Errorf("refresh: %d", rec.Code)
	}

	// Nothing anywhere holds the credentials.
	for _, path := range []string{"/api/v1/playlists", "/api/v1/playlists/" + p.ID, "/api/v1/channels", "/api/v1/channels/" + one} {
		if body := f.do("GET", path, f.admin, "").Body.String(); strings.Contains(body, "hunter2") {
			t.Errorf("%s leaks: %s", path, body)
		}
	}
	if strings.Contains(f.logs.String(), "hunter2") {
		t.Errorf("the log leaks:\n%s", f.logs.String())
	}

	if rec := f.do("DELETE", "/api/v1/playlists/"+p.ID, f.admin, ""); rec.Code != http.StatusNoContent {
		t.Errorf("delete: %d", rec.Code)
	}
	wantProblem(t, f.do("GET", "/api/v1/playlists/"+p.ID, f.admin, ""), http.StatusNotFound, "not_found")
	wantProblem(t, f.do("GET", "/api/v1/channels/"+one, f.admin, ""), http.StatusNotFound, "not_found")
}

// A client can tell what it has to wait for.
func TestRefreshState(t *testing.T) {
	f := newFixture(t, nil)
	f.net[testPlaylistURL] = "#EXTM3U\n#EXTINF:-1,One\nhttp://iptv.example.invalid/1.ts\n"
	p := decode[playlistResp](t, f.do("POST", "/api/v1/playlists", f.admin, `{"name":"Home","url":"`+testPlaylistURL+`"}`).Body.String())
	expect := func(playlist, guide string) {
		t.Helper()
		rec := f.do("GET", "/api/v1/playlists/"+p.ID, f.admin, "")
		if r := decode[playlistResp](t, rec.Body.String()).Refresh; r.Playlist.State != playlist || r.Guide.State != guide {
			t.Errorf("%s, want %s and %s", rec.Body, playlist, guide)
		}
	}
	expect("pending", "pending")
	refresh := func() {
		f.lib.RefreshPlaylist(t.Context(), p.ID)
		f.lib.RefreshGuide(t.Context(), p.ID)
	}
	refresh()
	expect("ok", "none")
	f.do("PATCH", "/api/v1/playlists/"+p.ID, f.admin, `{"guide_url":"`+testGuideURL+`"}`)
	expect("ok", "pending")
	refresh()
	expect("ok", "failed")
	delete(f.net, testPlaylistURL)
	refresh()
	expect("failed", "failed")
	f.do("POST", "/api/v1/playlists/"+p.ID+"/refresh", f.admin, "")
	expect("pending", "pending")
}

func TestPlaylistErrors(t *testing.T) {
	f := newFixture(t, nil)
	rec := f.do("POST", "/api/v1/playlists", f.admin, `{"name":"x","url":"ftp://iptv.example.invalid/secret-path"}`)
	wantProblem(t, rec, http.StatusBadRequest, "invalid_request")
	if strings.Contains(rec.Body.String(), "secret-path") {
		t.Errorf("the problem quotes the URL: %s", rec.Body)
	}
	wantProblem(t, f.do("POST", "/api/v1/playlists", f.admin, `{"name":"x"}`), http.StatusBadRequest, "invalid_request")
	wantProblem(t, f.do("POST", "/api/v1/playlists", f.admin, `{"name":"x","url":"`+testPlaylistURL+`","extra":1}`), http.StatusBadRequest, "invalid_request")
	wantProblem(t, f.do("PATCH", "/api/v1/playlists/nope", f.admin, `{"name":"x"}`), http.StatusNotFound, "not_found")
	wantProblem(t, f.do("DELETE", "/api/v1/playlists/nope", f.admin, ""), http.StatusNotFound, "not_found")
	wantProblem(t, f.do("POST", "/api/v1/playlists/nope/refresh", f.admin, ""), http.StatusNotFound, "not_found")
	wantProblem(t, f.do("GET", "/api/v1/playlists", "", ""), http.StatusUnauthorized, "unauthorized")
	for i := range 100 {
		if rec := f.do("POST", "/api/v1/playlists", f.admin, `{"name":"p`+string(rune('a'+i%26))+`","url":"`+testPlaylistURL+`"}`); rec.Code != http.StatusCreated {
			t.Fatalf("add %d: %d", i, rec.Code)
		}
	}
	wantProblem(t, f.do("POST", "/api/v1/playlists", f.admin, `{"name":"x","url":"`+testPlaylistURL+`"}`), http.StatusConflict, "limit_reached")

	rec = f.do("GET", "/api/v1/playlists?limit=60", f.admin, "")
	page := decode[pageJSON[playlistResp]](t, rec.Body.String())
	rec = f.do("GET", "/api/v1/playlists?limit=60&cursor="+page.NextCursor, f.admin, "")
	if rest := decode[pageJSON[playlistResp]](t, rec.Body.String()); len(page.Items)+len(rest.Items) != 100 || rest.NextCursor != "" {
		t.Errorf("pages: %d + %d", len(page.Items), len(rest.Items))
	}
}

func TestGuideParameters(t *testing.T) {
	f := newFixture(t, nil)
	from := t0.Format(time.RFC3339)
	bad := []string{
		"from=yesterday",
		"from=" + from + "&to=" + t0.Add(49*time.Hour).Format(time.RFC3339),
		"from=" + from + "&to=" + from,
		"cursor=eA", // base64url of "x": no guide position
		"channel=" + strings.Repeat("&channel=x", 100),
	}
	for _, q := range bad {
		wantProblem(t, f.do("GET", "/api/v1/guide?"+q, f.admin, ""), http.StatusBadRequest, "invalid_request")
	}
	if rec := f.do("GET", "/api/v1/guide?from="+url.QueryEscape(t0.Format(time.RFC3339))+"&to="+url.QueryEscape(t0.Add(48*time.Hour).Format(time.RFC3339)), f.admin, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"items":[]`) {
		t.Errorf("48 h: %d %s", rec.Code, rec.Body)
	}
}

func TestGuideCursorKeepsItsWindow(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	var m3u, guide strings.Builder
	m3u.WriteString("#EXTM3U\n")
	guide.WriteString("<tv>")
	for _, id := range []string{"a", "b", "c"} {
		m3u.WriteString("#EXTINF:-1 tvg-id=\"" + id + "\"," + id + "\nhttp://iptv.example.invalid/" + id + ".ts\n")
		guide.WriteString(`<programme start="` + t0.Format("20060102150405 -0700") + `" stop="` + t0.Add(time.Hour).Format("20060102150405 -0700") +
			`" channel="` + id + `"><title>T</title></programme>`)
	}
	guide.WriteString("</tv>")
	f.net[testPlaylistURL] = m3u.String()
	f.net[testGuideURL] = guide.String()
	rec := f.do("POST", "/api/v1/playlists", f.admin, `{"name":"x","url":"`+testPlaylistURL+`","guide_url":"`+testGuideURL+`"}`)
	id := decode[playlistResp](t, rec.Body.String()).ID
	f.lib.RefreshPlaylist(ctx, id)
	f.lib.RefreshGuide(ctx, id)

	first := decode[pageJSON[map[string]any]](t, f.do("GET", "/api/v1/guide?limit=1", f.admin, "").Body.String())
	f.clk.Advance(2 * time.Hour) // the programmes have ended: a fresh default window has none
	rest := decode[pageJSON[map[string]any]](t, f.do("GET", "/api/v1/guide?limit=5&cursor="+first.NextCursor, f.admin, "").Body.String())
	if len(first.Items) != 1 || len(rest.Items) != 2 {
		t.Errorf("pages: %d then %d", len(first.Items), len(rest.Items))
	}
	wantProblem(t, f.do("GET", "/api/v1/guide?cursor=eAB5", f.admin, ""), http.StatusBadRequest, "invalid_request") // "x\x00y"
}
