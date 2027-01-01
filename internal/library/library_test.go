package library

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/auth"
	"github.com/ralph/fibre-recorder/internal/clock"
	"github.com/ralph/fibre-recorder/internal/config"
	"github.com/ralph/fibre-recorder/internal/egress"
	"github.com/ralph/fibre-recorder/internal/store"
)

var t0 = time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC)

// fakeNet serves bodies by URL; a missing URL is a fetch error.
type fakeNet struct {
	mu     sync.Mutex
	bodies map[string][]byte
	calls  []string
	during func() // runs while a fetch is in flight, if set
}

func (f *fakeNet) set(u string, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bodies[u] = []byte(body)
}

func (f *fakeNet) Fetch(ctx context.Context, req egress.Request) (*egress.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req.URL)
	if f.during != nil {
		f.mu.Unlock()
		f.during()
		f.mu.Lock()
	}
	b, ok := f.bodies[req.URL]
	if !ok {
		return nil, &egress.Error{URL: "http://iptv.example.invalid/•••", Err: &egress.StatusError{Code: 404}}
	}
	u, _ := url.Parse(req.URL)
	return &egress.Response{Body: io.NopCloser(bytes.NewReader(b)), URL: u, Status: 200}, nil
}

type fixture struct {
	lib  *Library
	net  *fakeNet
	clk  *clock.Fake
	logs *bytes.Buffer
	cfg  config.Config
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, "fr.db"), filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f := &fixture{net: &fakeNet{bodies: map[string][]byte{}}, clk: clock.NewFake(t0), logs: &bytes.Buffer{}, cfg: config.Defaults("linux", "")}
	f.lib = New(st.DB(), f.clk, f.net, func() *config.Config { return &f.cfg }, slog.New(slog.NewTextHandler(f.logs, nil)))
	return f
}

func ptr[T any](v T) *T { return &v }

const plURL = "http://iptv.example.invalid/get.php?username=u&password=secret"

func (f *fixture) add(t *testing.T) Playlist {
	t.Helper()
	p, created, err := f.lib.Add(context.Background(), auth.Admin, Input{Name: ptr("Home"), URL: ptr(plURL)})
	if err != nil || !created {
		t.Fatal(err, created)
	}
	return p
}

func (f *fixture) channels(t *testing.T, playlistID string) map[string]Channel {
	t.Helper()
	cs, err := f.lib.Channels(context.Background(), auth.Admin, playlistID, "", 1000)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]Channel{}
	for _, c := range cs {
		m[c.Name] = c
	}
	return m
}

func TestAddValidates(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	bad := []Input{
		{Name: ptr("x")},
		{Name: ptr(" "), URL: ptr(plURL)},
		{Name: ptr("x"), URL: ptr("ftp://iptv.example.invalid/")},
		{Name: ptr("x"), URL: ptr("/relative")},
		{Name: ptr("x"), URL: ptr("http://" + strings.Repeat("a", MaxURL))},
		{Name: ptr("a\nb"), URL: ptr(plURL)},
		{Name: ptr("x"), URL: ptr(plURL), GuideURL: ptr("file:///etc/passwd")},
		{Name: ptr("x"), URL: ptr(plURL), ConnectionLimit: ptr(-1)},
		{Name: ptr("x"), URL: ptr(plURL), ConnectionLimit: ptr(MaxConnectionLimit + 1)},
	}
	for i, in := range bad {
		_, _, err := f.lib.Add(ctx, auth.Admin, in)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%d: %v", i, err)
		}
		if err != nil && strings.Contains(err.Error(), "example.invalid") {
			t.Errorf("%d: the error quotes the URL: %v", i, err)
		}
	}
	p, _, err := f.lib.Add(ctx, auth.Admin, Input{Name: ptr(" Home "), URL: ptr(plURL), GuideURL: ptr(""), ConnectionLimit: ptr(0)})
	if err != nil || p.Name != "Home" || p.GuideURL != "" || p.ConnectionLimit != 0 || !p.Playlist.NextAt.Equal(t0) {
		t.Errorf("%+v, %v", p, err)
	}
}

func TestClientRefUpdatesInsteadOfAdding(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a, created, err := f.lib.Add(ctx, auth.Admin, Input{Name: ptr("A"), URL: ptr(plURL), ClientRef: ptr("ref-1")})
	if err != nil || !created {
		t.Fatal(err)
	}
	b, created, err := f.lib.Add(ctx, auth.Admin, Input{Name: ptr("B"), URL: ptr(plURL), ClientRef: ptr("ref-1"), ConnectionLimit: ptr(1)})
	if err != nil || created || b.ID != a.ID || b.Name != "B" || b.ConnectionLimit != 1 {
		t.Errorf("%+v created=%v %v", b, created, err)
	}
	c, _, _ := f.lib.Add(ctx, auth.Admin, Input{Name: ptr("C"), URL: ptr(plURL), ClientRef: ptr("ref-2")})
	if _, err := f.lib.Update(ctx, auth.Admin, c.ID, Input{ClientRef: ptr("ref-1")}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("a taken client_ref: %v", err)
	}
}

func TestPlaylistCap(t *testing.T) {
	f := newFixture(t)
	for range MaxPlaylists {
		f.add(t)
	}
	if _, _, err := f.lib.Add(context.Background(), auth.Admin, Input{Name: ptr("x"), URL: ptr(plURL)}); !errors.Is(err, ErrTooMany) {
		t.Errorf("%v", err)
	}
}

func TestUpdateMakesRefreshDue(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.add(t)
	f.net.set(plURL, "#EXTM3U\n#EXTINF:-1,One\nhttp://iptv.example.invalid/1.ts\n")
	if err := f.lib.RefreshPlaylist(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	f.lib.RefreshGuide(ctx, p.ID)
	f.clk.Advance(time.Minute)
	p, _ = f.lib.Get(ctx, auth.Admin, p.ID)
	if !p.Playlist.NextAt.After(f.clk.Now()) || !p.Guide.NextAt.After(f.clk.Now()) {
		t.Fatalf("not refreshed: %+v", p)
	}
	same, _ := f.lib.Update(ctx, auth.Admin, p.ID, Input{URL: ptr(plURL), Name: ptr("Renamed")})
	if !same.Playlist.NextAt.Equal(p.Playlist.NextAt) || same.Name != "Renamed" {
		t.Errorf("the same URL made it due: %+v", same)
	}
	moved, _ := f.lib.Update(ctx, auth.Admin, p.ID, Input{URL: ptr(plURL + "&x=1"), GuideURL: ptr("http://iptv.example.invalid/xmltv.php")})
	if !moved.Playlist.NextAt.Equal(f.clk.Now()) || !moved.Guide.NextAt.Equal(f.clk.Now()) {
		t.Errorf("a new URL isn't due: %+v", moved)
	}
	if _, err := f.lib.Update(ctx, auth.Admin, "nope", Input{Name: ptr("x")}); !errors.Is(err, ErrNotFound) {
		t.Errorf("%v", err)
	}
	cleared, _ := f.lib.Update(ctx, auth.Admin, p.ID, Input{GuideURL: ptr(""), ConnectionLimit: ptr(0)})
	if cleared.GuideURL != "" || cleared.ConnectionLimit != 0 {
		t.Errorf("%+v", cleared)
	}
}

const list1 = `#EXTM3U url-tvg="http://iptv.example.invalid/xmltv.php"
#EXTINF:-1 tvg-id="one.example" tvg-chno="1" group-title="News",One
http://iptv.example.invalid/1.ts
#EXTINF:-1 tvg-id="two.example",Two HD
http://iptv.example.invalid/2hd.ts
#EXTINF:-1 tvg-id="two.example",Two SD
http://iptv.example.invalid/2sd.ts
#EXTINF:-1,No Id
http://iptv.example.invalid/noid.ts
#EXTINF:-1,Leaving
http://iptv.example.invalid/leaving.ts
`

// The second refresh reorders, renames, moves URLs, drops one and adds one.
const list2 = `#EXTM3U url-tvg="http://iptv.example.invalid/xmltv.php"
#EXTINF:-1 tvg-id="two.example",Two SD
http://iptv.example.invalid/2sd-new.ts
#EXTINF:-1,New
http://iptv.example.invalid/new.ts
#EXTINF:-1 tvg-id="one.example" tvg-chno="1" group-title="News",One (renamed)
http://iptv.example.invalid/1.ts?token=2
#EXTINF:-1,No Id
http://iptv.example.invalid/noid-moved.ts
#EXTINF:-1 tvg-id="two.example",Two HD
http://iptv.example.invalid/2hd.ts
`

func TestChannelIDsStayStable(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.add(t)
	f.net.set(plURL, list1)
	f.lib.RefreshPlaylist(ctx, p.ID)
	before := f.channels(t, p.ID)
	if len(before) != 5 || before["One"].Number != "1" || before["One"].Group != "News" {
		t.Fatalf("%+v", before)
	}
	p, _ = f.lib.Get(ctx, auth.Admin, p.ID)
	if p.M3UGuideURL != "http://iptv.example.invalid/xmltv.php" || p.Channels != 5 || p.Playlist.Error != "" {
		t.Errorf("%+v", p)
	}

	f.net.set(plURL, list2)
	f.clk.Advance(time.Hour)
	f.lib.RefreshPlaylist(ctx, p.ID)
	after := f.channels(t, p.ID)
	same := map[string]string{"One (renamed)": "One", "Two HD": "Two HD", "Two SD": "Two SD", "No Id": "No Id"}
	for now, was := range same {
		if after[now].ID != before[was].ID {
			t.Errorf("%s got a new id", now)
		}
	}
	if after["New"].ID == "" || after["New"].ID == before["Leaving"].ID {
		t.Errorf("new channel: %+v", after["New"])
	}
	if after["Leaving"].GoneAt.IsZero() || !after["One (renamed)"].GoneAt.IsZero() {
		t.Errorf("gone flags: %+v", after)
	}
	if after["Two SD"].Position != 0 || after["Two HD"].Position != 4 {
		t.Errorf("positions: %+v", after)
	}
	s, _ := f.lib.StreamFor(ctx, after["Two SD"].ID)
	if s.URL != "http://iptv.example.invalid/2sd-new.ts" {
		t.Errorf("stream %q", s.URL)
	}
	p, _ = f.lib.Get(ctx, auth.Admin, p.ID)
	if p.Channels != 5 || !p.Guide.NextAt.Equal(f.clk.Now()) {
		t.Errorf("a new channel should make the guide due: %+v", p)
	}

	// The channel that left comes back with its old id.
	f.net.set(plURL, list1)
	f.lib.RefreshPlaylist(ctx, p.ID)
	back := f.channels(t, p.ID)
	if back["Leaving"].ID != before["Leaving"].ID || !back["Leaving"].GoneAt.IsZero() {
		t.Errorf("returning channel: %+v", back["Leaving"])
	}
}

func TestFailedRefreshKeepsChannels(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.add(t)
	f.net.set(plURL, list1)
	f.lib.RefreshPlaylist(ctx, p.ID)
	for i, body := range []string{"#EXTM3U\n", "<html>expired</html>"} {
		f.net.set(plURL, body)
		if err := f.lib.RefreshPlaylist(ctx, p.ID); err != nil {
			t.Fatal(err)
		}
		got, _ := f.lib.Get(ctx, auth.Admin, p.ID)
		if got.Channels != 5 || got.Playlist.Error == "" || got.Playlist.Failures != i+1 {
			t.Errorf("%q: %+v", body, got.Playlist)
		}
	}
	got, _ := f.lib.Get(ctx, auth.Admin, p.ID)
	if want := f.clk.Now().Add(10 * time.Minute); !got.Playlist.NextAt.Equal(want) {
		t.Errorf("second retry at %v, want %v", got.Playlist.NextAt, want)
	}

	delete(f.net.bodies, plURL)
	f.lib.RefreshPlaylist(ctx, p.ID)
	got, _ = f.lib.Get(ctx, auth.Admin, p.ID)
	if strings.Contains(got.Playlist.Error, "secret") || !strings.Contains(got.Playlist.Error, "404") {
		t.Errorf("error %q", got.Playlist.Error)
	}
	if strings.Contains(f.logs.String(), "secret") || strings.Contains(f.logs.String(), "get.php") {
		t.Errorf("the log has the URL:\n%s", f.logs.String())
	}

	f.net.set(plURL, list1)
	f.lib.RefreshPlaylist(ctx, p.ID)
	got, _ = f.lib.Get(ctx, auth.Admin, p.ID)
	if got.Playlist.Error != "" || got.Playlist.Failures != 0 || !got.Playlist.NextAt.Equal(f.clk.Now().Add(24*time.Hour)) {
		t.Errorf("after success: %+v", got.Playlist)
	}
}

func TestRetryAt(t *testing.T) {
	for failures, want := range map[int]time.Duration{1: 5 * time.Minute, 2: 10 * time.Minute, 4: 40 * time.Minute, 9: 6 * time.Hour, 100: 6 * time.Hour} {
		if got := retryAt(t0, failures, 6*time.Hour).Sub(t0); got != want {
			t.Errorf("%d failures: %v, want %v", failures, got, want)
		}
	}
}

const guideURL = "http://iptv.example.invalid/xmltv.php"

// at formats a time as XMLTV does, relative to t0.
func at(d time.Duration) string { return t0.Add(d).Format("20060102150405 -0700") }

func guideBody() string {
	return `<?xml version="1.0" encoding="UTF-8"?><tv>
<channel id="one.example"><display-name>One</display-name></channel>
<channel id="noid.guide"><display-name>no  ID</display-name></channel>
<programme start="` + at(-26*time.Hour) + `" stop="` + at(-25*time.Hour) + `" channel="one.example"><title>Too old</title></programme>
<programme start="` + at(-2*time.Hour) + `" stop="` + at(-time.Hour) + `" channel="one.example"><title>Earlier</title></programme>
<programme start="` + at(0) + `" stop="` + at(time.Hour) + `" channel="one.example"><title>News</title><episode-num system="xmltv_ns">0.4.</episode-num></programme>
<programme start="` + at(time.Hour) + `" channel="one.example"><title>Film</title></programme>
<programme start="` + at(3*time.Hour) + `" stop="` + at(4*time.Hour) + `" channel="one.example"><title>Late</title></programme>
<programme start="` + at(5*time.Hour) + `" channel="one.example"><title>Last, no stop</title></programme>
<programme start="` + at(0) + `" stop="` + at(2*time.Hour) + `" channel="two.example"><title>Shared</title></programme>
<programme start="` + at(0) + `" stop="` + at(2*time.Hour) + `" channel="noid.guide"><title>By name</title></programme>
<programme start="` + at(0) + `" stop="` + at(2*time.Hour) + `" channel="unknown"><title>Nobody</title></programme>
<programme start="` + at(20*24*time.Hour) + `" stop="` + at(20*24*time.Hour+time.Hour) + `" channel="one.example"><title>Too far</title></programme>
</tv>`
}

func titles(ps []Programme) string {
	var s []string
	for _, p := range ps {
		s = append(s, p.Title)
	}
	return strings.Join(s, "|")
}

func TestGuideImport(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.add(t)
	f.net.set(plURL, list1)
	f.lib.RefreshPlaylist(ctx, p.ID)
	f.net.set(guideURL, guideBody())
	if err := f.lib.RefreshGuide(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := f.lib.Get(ctx, auth.Admin, p.ID)
	if got.Guide.Error != "" || got.Guide.RefreshedAt.IsZero() {
		t.Fatalf("%+v", got.Guide)
	}
	ch := f.channels(t, p.ID)
	ps, err := f.lib.Guide(ctx, auth.Admin, []string{ch["One"].ID}, t0.Add(-48*time.Hour), t0.Add(48*time.Hour), GuideCursor{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if titles(ps) != "Earlier|News|Film|Late" {
		t.Errorf("one: %s", titles(ps))
	}
	if ps[2].End != t0.Add(3*time.Hour) || ps[1].Episode != "S01E05" {
		t.Errorf("film end %v, news episode %q", ps[2].End, ps[1].Episode)
	}
	for _, name := range []string{"Two HD", "Two SD"} {
		ps, _ := f.lib.Guide(ctx, auth.Admin, []string{ch[name].ID}, t0, t0.Add(time.Hour), GuideCursor{}, 10)
		if titles(ps) != "Shared" {
			t.Errorf("%s: %s", name, titles(ps))
		}
	}
	ps, _ = f.lib.Guide(ctx, auth.Admin, []string{ch["No Id"].ID}, t0, t0.Add(time.Hour), GuideCursor{}, 10)
	if titles(ps) != "By name" {
		t.Errorf("by name: %s", titles(ps))
	}

	// A new guide drops "Earlier" (past: kept) and "Late" (future: removed)
	// and moves "Film".
	f.clk.Advance(30 * time.Minute)
	body := strings.Replace(guideBody(), `channel="one.example"><title>Earlier`, `channel="nobody.example"><title>Earlier`, 1)
	body = strings.Replace(body, `<title>Late</title>`, `<title>Other</title>`, 1)
	body = strings.Replace(body, `start="`+at(time.Hour)+`" channel="one.example"><title>Film`, `start="`+at(90*time.Minute)+`" channel="one.example"><title>Film`, 1)
	f.net.set(guideURL, body)
	f.lib.RefreshGuide(ctx, p.ID)
	ps, _ = f.lib.Guide(ctx, auth.Admin, []string{ch["One"].ID}, t0.Add(-48*time.Hour), t0.Add(48*time.Hour), GuideCursor{}, 100)
	if titles(ps) != "Earlier|News|Film|Other" || !ps[2].Start.Equal(t0.Add(90*time.Minute)) {
		t.Errorf("after the second import: %s %+v", titles(ps), ps)
	}

	// Something else was on then: it takes the place, however short it was.
	if _, err := f.lib.db.Exec(`INSERT INTO programmes (channel_id, start, end, title) SELECT channel_id, start, strftime('%Y-%m-%dT%H:%M:%fZ', start, '+3 minutes'), 'Short' FROM programmes WHERE title = 'Earlier'`); err != nil {
		t.Fatal(err)
	}
	f.net.set(guideURL, strings.Replace(guideBody(), `<title>Earlier</title>`, `<title>x</title>`, 1))
	f.lib.RefreshGuide(ctx, p.ID)
	ps, _ = f.lib.Guide(ctx, auth.Admin, []string{ch["One"].ID}, t0.Add(-48*time.Hour), t0.Add(48*time.Hour), GuideCursor{}, 100)
	if titles(ps) != "x|News|Film|Late" {
		t.Errorf("after the third import: %s", titles(ps))
	}
}

func TestGzipGuide(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.add(t)
	f.net.set(plURL, list1)
	f.lib.RefreshPlaylist(ctx, p.ID)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Write([]byte(guideBody()))
	zw.Close()
	f.net.set(guideURL, buf.String())
	f.lib.RefreshGuide(ctx, p.ID)
	ps, _ := f.lib.Guide(ctx, auth.Admin, nil, t0, t0.Add(time.Minute), GuideCursor{}, 100)
	if titles(ps) != "News|Shared|Shared|By name" { // the order follows the channel ids
		t.Errorf("%d programmes: %s", len(ps), titles(ps))
	}
}

func TestGuidePaging(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.add(t)
	f.net.set(plURL, list1)
	f.lib.RefreshPlaylist(ctx, p.ID)
	f.net.set(guideURL, guideBody())
	f.lib.RefreshGuide(ctx, p.ID)
	var all []Programme
	cur := GuideCursor{}
	for {
		page, err := f.lib.Guide(ctx, auth.Admin, nil, t0.Add(-48*time.Hour), t0.Add(48*time.Hour), cur, 2)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, page...)
		if len(page) < 2 {
			break
		}
		k, ok := ParseGuideCursor(CursorAfter(page[1].ChannelID, page[1].Start, page[1].Title).Key())
		if !ok {
			t.Fatal("cursor")
		}
		cur = k
	}
	if titles(all) != "Earlier|News|Film|Late|Shared|Shared|By name" {
		t.Errorf("%d programmes over pages: %s", len(all), titles(all))
	}
	if _, ok := ParseGuideCursor("garbage"); ok {
		t.Error("garbage cursor accepted")
	}
}

func TestGuideFailureAndNoGuide(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.add(t)
	f.net.set(plURL, "#EXTM3U\n#EXTINF:-1,One\nhttp://iptv.example.invalid/1.ts\n")
	f.lib.RefreshPlaylist(ctx, p.ID)
	f.lib.RefreshGuide(ctx, p.ID)
	got, _ := f.lib.Get(ctx, auth.Admin, p.ID)
	if got.Guide.Error != "" || !got.Guide.NextAt.Equal(t0.Add(6*time.Hour)) {
		t.Errorf("no guide URL: %+v", got.Guide)
	}
	f.lib.Update(ctx, auth.Admin, p.ID, Input{GuideURL: ptr(guideURL)})
	f.net.set(guideURL, "<html>no</html>")
	f.lib.RefreshGuide(ctx, p.ID)
	got, _ = f.lib.Get(ctx, auth.Admin, p.ID)
	if got.Guide.Error == "" || got.Guide.Failures != 1 {
		t.Errorf("bad guide: %+v", got.Guide)
	}
}

func TestRunRefreshesWhenDue(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.lib.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	f.net.set(plURL, list1)
	f.net.set(guideURL, guideBody())
	p := f.add(t) // pokes the loop
	waitFor(t, func() bool {
		got, _ := f.lib.Get(context.Background(), auth.Admin, p.ID)
		return !got.Guide.RefreshedAt.IsZero()
	})
	calls := func() int { f.net.mu.Lock(); defer f.net.mu.Unlock(); return len(f.net.calls) }
	if n := calls(); n != 2 {
		t.Fatalf("%d fetches, want playlist and guide", n)
	}
	waitFor(t, func() bool { return f.clk.Waiters() > 0 })
	f.clk.Advance(6 * time.Hour)
	waitFor(t, func() bool { return calls() == 3 })
	f.net.mu.Lock()
	last := f.net.calls[2]
	f.net.mu.Unlock()
	if last != guideURL {
		t.Errorf("after 6 h fetched %s, want the guide", last)
	}
	if err := f.lib.RequestRefresh(context.Background(), auth.Admin, p.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return calls() == 5 })
	if err := f.lib.RequestRefresh(context.Background(), auth.Admin, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("%v", err)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// statusOf is the status the scheduler stores with each state (spec §5),
// for the states these tests use.
var statusOf = map[string]string{"scheduled": "scheduled", "waiting": "scheduled", "recording": "recording", "ending": "finalizing", "done": "completed"}

// recording puts a recording of a channel into the database.
func (f *fixture) recording(t *testing.T, id, channel, state string, end time.Time) {
	t.Helper()
	if _, err := f.lib.db.Exec(`INSERT INTO recordings (id, origin, title, channel_id, channel_name, follow_guide, start_at, end_at, padding_before, padding_after,
		asked_at, effective_start, effective_end, state, status, created_at, updated_at) VALUES (?, 'manual', 'x', ?, 'One', 0, '', '', 0, 0, '', '', ?, ?, ?, '', '')`,
		id, channel, store.Time(end), state, statusOf[state]); err != nil {
		t.Fatal(err)
	}
}

// Recordings that are scheduled or running keep their playlist; others
// outlive it.
func TestDeleteWithRecordings(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.add(t)
	f.net.set(plURL, list1)
	f.lib.RefreshPlaylist(ctx, p.ID)
	channel := f.channels(t, p.ID)["One"].ID
	for i, state := range []string{"scheduled", "waiting", "recording", "ending", "done", "recording"} { // the last one is over
		f.recording(t, string(rune('a'+i)), channel, state, t0.Add(time.Duration(5-i)*time.Hour))
	}
	var used *InUseError
	if err := f.lib.Delete(ctx, auth.Admin, p.ID); !errors.As(err, &used) || strings.Join(used.Recordings, " ") != "a b c" {
		t.Errorf("%v", err)
	}
	if _, err := f.lib.db.Exec(`DELETE FROM recordings WHERE id IN ('a', 'b', 'c')`); err != nil {
		t.Fatal(err)
	}
	if err := f.lib.Delete(ctx, auth.Admin, p.ID); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.lib.db.QueryRow(`SELECT count(*) FROM recordings WHERE channel_id IS NULL`).Scan(&n); err != nil || n != 3 {
		t.Errorf("%d recordings left, %v", n, err)
	}
}

func TestDeleteCascades(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.add(t)
	f.net.set(plURL, list1)
	f.lib.RefreshPlaylist(ctx, p.ID)
	f.net.set(guideURL, guideBody())
	f.lib.RefreshGuide(ctx, p.ID)
	if err := f.lib.Delete(ctx, auth.Admin, p.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.lib.Delete(ctx, auth.Admin, p.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("%v", err)
	}
	cs, _ := f.lib.Channels(ctx, auth.Admin, "", "", 100)
	ps, _ := f.lib.Guide(ctx, auth.Admin, nil, t0.Add(-48*time.Hour), t0.Add(48*time.Hour), GuideCursor{}, 100)
	if len(cs) != 0 || len(ps) != 0 {
		t.Errorf("left over: %d channels, %d programmes", len(cs), len(ps))
	}
}

func TestChangeDuringRefreshStaysDue(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.add(t) // playlist and guide due at t0
	// While the refresh that was due at t0 runs, the client moves the
	// playlist and asks for a guide refresh.
	f.clk.Advance(time.Minute)
	f.lib.Update(ctx, auth.Admin, p.ID, Input{URL: ptr(plURL + "&new=1")})
	f.lib.RequestRefresh(ctx, auth.Admin, p.ID)
	if err := f.lib.record(ctx, p.ID, kindPlaylist, p.Playlist.Generation, time.Hour, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.lib.record(ctx, p.ID, kindGuide, p.Guide.Generation, time.Hour, errors.New("x")); err != nil {
		t.Fatal(err)
	}
	got, _ := f.lib.Get(ctx, auth.Admin, p.ID)
	if got.Playlist.NextAt.After(f.clk.Now()) || !got.Playlist.RefreshedAt.IsZero() || got.Guide.Failures != 0 || got.Guide.NextAt.After(f.clk.Now()) {
		t.Errorf("a stale refresh was stored: %+v", got)
	}
	// The refresh that is due now is stored.
	if err := f.lib.record(ctx, p.ID, kindGuide, got.Guide.Generation, time.Hour, errors.New("x")); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.lib.Get(ctx, auth.Admin, p.ID); got.Guide.Failures != 1 || !got.Guide.NextAt.Equal(f.clk.Now().Add(firstRetry)) {
		t.Errorf("the current refresh wasn't stored: %+v", got.Guide)
	}
}

func TestBareURLListGetsNames(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.add(t)
	f.net.set(plURL, "#EXTM3U\nhttp://iptv.example.invalid/a.ts\n#EXTINF:-1 tvg-id=\"b.example\",\nhttp://iptv.example.invalid/b.ts\n")
	f.lib.RefreshPlaylist(ctx, p.ID)
	cs := f.channels(t, p.ID)
	if cs["Channel 1"].ID == "" || cs["b.example"].ID == "" {
		t.Errorf("%+v", cs)
	}
}

func TestConcurrentClientRefAddsOnce(t *testing.T) {
	f := newFixture(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	created := 0
	errs := []error{}
	for range 8 {
		wg.Go(func() {
			_, c, err := f.lib.Add(context.Background(), auth.Admin, Input{Name: ptr("A"), URL: ptr(plURL), ClientRef: ptr("same")})
			mu.Lock()
			defer mu.Unlock()
			if c {
				created++
			}
			if err != nil {
				errs = append(errs, err)
			}
		})
	}
	wg.Wait()
	ps, _ := f.lib.List(context.Background(), auth.Admin, "", 10)
	if created != 1 || len(errs) > 0 || len(ps) != 1 {
		t.Errorf("created %d, errors %v, playlists %d", created, errs, len(ps))
	}
}

func TestClientRefReplacesOptionalFields(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.lib.Add(ctx, auth.Admin, Input{Name: ptr("A"), URL: ptr(plURL), ClientRef: ptr("r"), GuideURL: ptr(guideURL), ConnectionLimit: ptr(2)})
	p, created, err := f.lib.Add(ctx, auth.Admin, Input{Name: ptr("A"), URL: ptr(plURL), ClientRef: ptr("r")})
	if err != nil || created || p.GuideURL != "" || p.ConnectionLimit != 0 {
		t.Errorf("%+v %v %v", p, created, err)
	}
}

func TestUnchangedChannelsAreNotRewritten(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.add(t)
	f.net.set(plURL, list1)
	f.lib.RefreshPlaylist(ctx, p.ID)
	f.clk.Advance(time.Hour)
	f.lib.RefreshPlaylist(ctx, p.ID)
	var rewritten int
	f.lib.db.QueryRow(`SELECT count(*) FROM channels WHERE updated_at != ?`, store.Time(t0)).Scan(&rewritten)
	if rewritten != 0 {
		t.Errorf("an identical refresh rewrote %d channels", rewritten)
	}
}

func TestOverlongProgrammesDropped(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.add(t)
	f.net.set(plURL, list1)
	f.lib.RefreshPlaylist(ctx, p.ID)
	f.net.set(guideURL, `<tv>
<programme start="`+at(0)+`" stop="`+at(25*time.Hour)+`" channel="one.example"><title>Filler</title></programme>
<programme start="`+at(time.Hour)+`" channel="one.example"><title>Open</title></programme>
<programme start="`+at(30*time.Hour)+`" stop="`+at(31*time.Hour)+`" channel="one.example"><title>Next day</title></programme>
<programme start="`+at(31*time.Hour)+`" stop="`+at(32*time.Hour)+`" channel="one.example"><title>Day</title></programme>
</tv>`)
	f.lib.RefreshGuide(ctx, p.ID)
	ps, _ := f.lib.Guide(ctx, auth.Admin, nil, t0, t0.Add(48*time.Hour), GuideCursor{}, 100)
	if titles(ps) != "Next day|Day" {
		t.Errorf("%s", titles(ps))
	}
}

func TestQueriesUseIndexes(t *testing.T) {
	f := newFixture(t)
	plan := func(q string, args ...any) string {
		rows, err := f.lib.db.Query(`EXPLAIN QUERY PLAN `+q, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			rows.Scan(&id, &parent, &unused, &detail)
			out = append(out, detail)
		}
		return strings.Join(out, "; ")
	}
	for q, want := range map[string]string{
		`SELECT id FROM channels WHERE id > '' AND playlist_id = 'p' ORDER BY id LIMIT 10`:                         "channels_playlist",
		`SELECT count(*) FROM channels c WHERE c.playlist_id = 'p' AND c.gone_at IS NULL`:                          "channels_listed",
		`DELETE FROM programmes WHERE start < 'x' AND end < 'x'`:                                                   "programmes_time",
		`SELECT title FROM programmes WHERE start < 'b' AND start > 'a' AND end > 'a' ORDER BY channel_id LIMIT 5`: "programmes_time",
	} {
		if got := plan(q); !strings.Contains(got, want) || strings.Contains(got, "TEMP B-TREE") && want == "channels_playlist" {
			t.Errorf("%s\n  plan: %s\n  want %s", q, got, want)
		}
	}
}

func TestBareURLListKeepsIDsWhenEntriesMove(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.add(t)
	f.net.set(plURL, "#EXTM3U\nhttp://iptv.example.invalid/a.ts\nhttp://iptv.example.invalid/b.ts\nhttp://iptv.example.invalid/c.ts\n")
	f.lib.RefreshPlaylist(ctx, p.ID)
	ids := map[string]string{}
	for _, c := range f.channels(t, p.ID) {
		s, _ := f.lib.StreamFor(ctx, c.ID)
		ids[s.URL] = c.ID
	}
	f.net.set(plURL, "#EXTM3U\nhttp://iptv.example.invalid/b.ts\nhttp://iptv.example.invalid/c.ts\n")
	f.lib.RefreshPlaylist(ctx, p.ID)
	cs, _ := f.lib.Channels(ctx, auth.Admin, p.ID, "", 10)
	for _, c := range cs {
		s, _ := f.lib.StreamFor(ctx, c.ID)
		if c.GoneAt.IsZero() && ids[s.URL] != c.ID {
			t.Errorf("%s changed its id", s.URL)
		}
	}
}

func TestSupersededRefreshPublishesNothing(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.add(t)
	f.net.set(plURL, list1)
	f.net.set(guideURL, guideBody())
	// A refresh request arrives while each download runs.
	f.net.during = func() { f.lib.RequestRefresh(ctx, auth.Admin, p.ID) }
	f.lib.RefreshPlaylist(ctx, p.ID)
	if cs, _ := f.lib.Channels(ctx, auth.Admin, p.ID, "", 10); len(cs) != 0 {
		t.Errorf("published %d channels", len(cs))
	}
	f.net.during = nil
	f.lib.RefreshPlaylist(ctx, p.ID)
	f.net.during = func() { f.lib.RequestRefresh(ctx, auth.Admin, p.ID) }
	f.lib.RefreshGuide(ctx, p.ID)
	if ps, _ := f.lib.Guide(ctx, auth.Admin, nil, t0.Add(-48*time.Hour), t0, GuideCursor{}, 100); len(ps) != 0 {
		t.Errorf("published %s", titles(ps))
	}
	if got, _ := f.lib.Get(ctx, auth.Admin, p.ID); got.Guide.NextAt.After(f.clk.Now()) || got.Guide.Error != "" {
		t.Errorf("the newer request isn't due: %+v", got.Guide)
	}
}

func TestOnAirProgrammeTakesCorrection(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.add(t)
	f.net.set(plURL, list1)
	f.lib.RefreshPlaylist(ctx, p.ID)
	prog := func(stop time.Duration) string {
		return `<tv><programme start="` + at(0) + `" stop="` + at(stop) + `" channel="one.example"><title>Match</title></programme></tv>`
	}
	f.net.set(guideURL, prog(time.Hour))
	f.lib.RefreshGuide(ctx, p.ID)
	f.clk.Advance(90 * time.Minute) // the old listing says it has ended
	f.net.set(guideURL, prog(2*time.Hour))
	f.lib.RequestRefresh(ctx, auth.Admin, p.ID)
	f.lib.RefreshGuide(ctx, p.ID)
	ps, _ := f.lib.Guide(ctx, auth.Admin, nil, t0, t0.Add(3*time.Hour), GuideCursor{}, 10)
	if len(ps) != 1 || !ps[0].End.Equal(t0.Add(2*time.Hour)) {
		t.Errorf("%+v", ps)
	}
}

func TestStopTakenFromProgrammeBeyondHorizon(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.add(t)
	f.net.set(plURL, list1)
	f.lib.RefreshPlaylist(ctx, p.ID)
	edge := guideAhead - time.Hour
	f.net.set(guideURL, `<tv>
<programme start="`+at(edge)+`" channel="one.example"><title>Edge</title></programme>
<programme start="`+at(edge+2*time.Hour)+`" channel="one.example"><title>Beyond</title></programme>
</tv>`)
	f.lib.RefreshGuide(ctx, p.ID)
	ps, _ := f.lib.Guide(ctx, auth.Admin, nil, t0.Add(edge), t0.Add(edge+48*time.Hour), GuideCursor{}, 10)
	if titles(ps) != "Edge" || !ps[0].End.Equal(t0.Add(edge+2*time.Hour)) {
		t.Errorf("%+v", ps)
	}
}

func TestGuideChannelFeedsIDAndNameMatches(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.add(t)
	f.net.set(plURL, `#EXTM3U
#EXTINF:-1 tvg-id="x.example",X HD
http://iptv.example.invalid/xhd.ts
#EXTINF:-1,X
http://iptv.example.invalid/x.ts
`)
	f.lib.RefreshPlaylist(ctx, p.ID)
	f.net.set(guideURL, `<tv><channel id="x.example"><display-name>X</display-name></channel>
<programme start="`+at(0)+`" stop="`+at(time.Hour)+`" channel="x.example"><title>T</title></programme></tv>`)
	f.lib.Update(ctx, auth.Admin, p.ID, Input{GuideURL: ptr(guideURL)})
	f.lib.RefreshGuide(ctx, p.ID)
	ps, _ := f.lib.Guide(ctx, auth.Admin, nil, t0, t0.Add(time.Hour), GuideCursor{}, 10)
	if len(ps) != 2 {
		t.Errorf("%d programmes, want one per channel", len(ps))
	}
}

func TestArtworkIsNeverASourceURL(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.add(t)
	f.net.set(plURL, `#EXTM3U url-tvg="`+guideURL+`"
#EXTINF:-1 tvg-id="a" tvg-logo="http://iptv.example.invalid/a.ts?token=s",A
http://iptv.example.invalid/a.ts?token=s
#EXTINF:-1 tvg-id="b" tvg-logo="http://img.example.invalid/b.png",B
http://iptv.example.invalid/b.ts
`)
	f.lib.RefreshPlaylist(ctx, p.ID)
	cs := f.channels(t, p.ID)
	if cs["A"].Logo != "" || cs["B"].Logo == "" {
		t.Errorf("logos: %q %q", cs["A"].Logo, cs["B"].Logo)
	}
	f.net.set(guideURL, `<tv><programme start="`+at(0)+`" stop="`+at(time.Hour)+`" channel="a"><title>T</title><icon src="`+guideURL+`"/></programme></tv>`)
	f.lib.RefreshGuide(ctx, p.ID)
	if ps, _ := f.lib.Guide(ctx, auth.Admin, nil, t0, t0.Add(time.Hour), GuideCursor{}, 10); len(ps) != 1 || ps[0].Image != "" {
		t.Errorf("%+v", ps)
	}
}

func TestClientRefAtCapUpdates(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.lib.Add(ctx, auth.Admin, Input{Name: ptr("A"), URL: ptr(plURL), ClientRef: ptr("ref")})
	for range MaxPlaylists - 1 {
		f.add(t)
	}
	if p, created, err := f.lib.Add(ctx, auth.Admin, Input{Name: ptr("B"), URL: ptr(plURL), ClientRef: ptr("ref")}); err != nil || created || p.Name != "B" {
		t.Errorf("%+v, %v, %v", p, created, err)
	}
	if _, _, err := f.lib.Add(ctx, auth.Admin, Input{Name: ptr("C"), URL: ptr(plURL)}); !errors.Is(err, ErrTooMany) {
		t.Errorf("one more: %v", err)
	}
	// What is there already can be had by somebody else.
	if _, created, err := f.lib.Add(ctx, f.person(t, "Ada"), Input{Name: ptr("C"), URL: ptr(plURL)}); err != nil || created {
		t.Errorf("%v, %v", created, err)
	}
}

func TestSameNamedChannelsKeepTheirURLs(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.add(t)
	f.net.set(plURL, "#EXTM3U\n#EXTINF:-1,Dup\nhttp://iptv.example.invalid/1.ts\n#EXTINF:-1,Dup\nhttp://iptv.example.invalid/2.ts\n")
	f.lib.RefreshPlaylist(ctx, p.ID)
	ids := map[string]string{}
	cs, _ := f.lib.Channels(ctx, auth.Admin, p.ID, "", 10)
	for _, c := range cs {
		s, _ := f.lib.StreamFor(ctx, c.ID)
		ids[s.URL] = c.ID
	}
	f.net.set(plURL, "#EXTM3U\n#EXTINF:-1,Dup\nhttp://iptv.example.invalid/2.ts\n#EXTINF:-1,Dup\nhttp://iptv.example.invalid/1.ts\n")
	f.lib.RequestRefresh(ctx, auth.Admin, p.ID)
	f.lib.RefreshPlaylist(ctx, p.ID)
	cs, _ = f.lib.Channels(ctx, auth.Admin, p.ID, "", 10)
	for _, c := range cs {
		if s, _ := f.lib.StreamFor(ctx, c.ID); ids[s.URL] != c.ID {
			t.Errorf("%s changed its id", s.URL)
		}
	}
}

// person makes a person, whose id is the name.
func (f *fixture) person(t *testing.T, name string) string {
	t.Helper()
	if _, err := f.lib.db.Exec(`INSERT INTO people (id, name, created_at) VALUES (?1, ?1, '')`, name); err != nil {
		t.Fatal(err)
	}
	return name
}

func TestSharedPlaylist(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	ada, ben := f.person(t, "ada"), f.person(t, "ben")
	const newURL, otherGuide = plURL + "&new=1", guideURL + "&other=1"
	add := func(by string, in Input, created bool) Playlist {
		t.Helper()
		p, got, err := f.lib.Add(ctx, by, in)
		if err != nil || got != created {
			t.Fatalf("created %v, %v", got, err)
		}
		return p
	}
	// want checks what a person sees.
	want := func(by, id, name, ref, url, guide string, limit int) {
		t.Helper()
		p, err := f.lib.Get(ctx, by, id)
		if err != nil || p.Name != name || p.ClientRef != ref || p.URL != url || p.GuideURL != guide || p.ConnectionLimit != limit {
			t.Errorf("%s sees %+v, %v", by, p, err)
		}
	}
	list := func(name, url, guide string, limit int) Input {
		return Input{Name: &name, ClientRef: ptr("ref"), URL: &url, GuideURL: &guide, ConnectionLimit: &limit}
	}
	p := add(ada, list("Ada's", plURL, "", 2), true)
	same := add(ben, list("Ben's", plURL+"#ben", guideURL, 1), false)
	if same.ID != p.ID {
		t.Fatal("the same address is another playlist")
	}
	// Ben had something to say about the guide, but not about the limit.
	want(ada, p.ID, "Ada's", "ref", plURL, guideURL, 2)
	want(ben, p.ID, "Ben's", "ref", plURL, guideURL, 2)
	want(auth.Admin, p.ID, "Ada's", "ref", plURL, guideURL, 2)
	if all, err := f.lib.List(ctx, auth.Admin, "", 10); err != nil || len(all) != 1 {
		t.Errorf("the admin has %d, %v", len(all), err)
	}

	f.net.set(plURL, list1)
	f.net.set(newURL, list1)
	f.net.set(guideURL, guideBody())
	f.lib.RefreshPlaylist(ctx, p.ID)
	f.lib.RefreshGuide(ctx, p.ID)
	due := func() string {
		now, _ := f.lib.Get(ctx, auth.Admin, p.ID)
		playlist, guide := now.RefreshStates(f.clk.Now())
		return playlist + " " + guide
	}
	// Nothing new from Ada: that doesn't undo what Ben has set.
	add(ada, list("Ada's", plURL, "", 2), false)
	want(ada, p.ID, "Ada's", "ref", plURL, guideURL, 2)
	if due() != "ok ok" {
		t.Errorf("refresh: %s", due())
	}
	// A new password goes for both, and Ben's app, which doesn't know it yet,
	// doesn't bring the old one back.
	add(ada, list("Ada's", newURL, "", 2), false)
	add(ben, list("Ben's new", plURL, guideURL, 1), false)
	want(ada, p.ID, "Ada's", "ref", newURL, guideURL, 2)
	want(ben, p.ID, "Ben's new", "ref", newURL, guideURL, 2)
	if due() != "pending ok" {
		t.Errorf("refresh: %s", due())
	}
	f.lib.RefreshPlaylist(ctx, p.ID)
	add(ben, list("Ben's", newURL, otherGuide, 3), false)
	want(ada, p.ID, "Ada's", "ref", newURL, otherGuide, 3)
	if due() != "ok pending" {
		t.Errorf("refresh: %s", due())
	}
	// Whoever changes it on purpose, changes it.
	if _, err := f.lib.Update(ctx, ada, p.ID, Input{Name: ptr("TV"), ConnectionLimit: ptr(2)}); err != nil {
		t.Fatal(err)
	}
	want(ben, p.ID, "Ben's", "ref", newURL, otherGuide, 2)
	if _, err := f.lib.Update(ctx, auth.Admin, p.ID, Input{Name: ptr("Ada's"), GuideURL: ptr("")}); err != nil {
		t.Fatal(err)
	}
	want(ada, p.ID, "Ada's", "ref", newURL, "", 2)
	want(ben, p.ID, "Ben's", "ref", newURL, "", 2)

	// What the admin has put right isn't undone by an app that doesn't know.
	fixed := newURL + "&fixed=1"
	if _, err := f.lib.Update(ctx, auth.Admin, p.ID, Input{URL: &fixed}); err != nil {
		t.Fatal(err)
	}
	add(ada, list("Ada's", newURL, "", 2), false)
	want(ada, p.ID, "Ada's", "ref", fixed, "", 2)
	if _, err := f.lib.Update(ctx, ada, p.ID, Input{URL: ptr(newURL)}); err != nil {
		t.Fatal(err)
	}

	// The admin can name it, but by the client_ref an app finds its own.
	if _, err := f.lib.Update(ctx, auth.Admin, p.ID, Input{ClientRef: ptr("other")}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("the admin's client_ref: %v", err)
	}
	want(ada, p.ID, "Ada's", "ref", newURL, "", 2)

	// A second one with the same address is Ada's own wish.
	second := add(ada, Input{Name: ptr("Again"), URL: ptr(newURL)}, true)
	if err := f.lib.Delete(ctx, ada, second.ID); err != nil {
		t.Fatal(err)
	}

	channel := f.channels(t, p.ID)["One"].ID
	for _, r := range []string{ada, ben} {
		f.recording(t, r, channel, "scheduled", t0.Add(time.Hour))
		if _, err := f.lib.db.Exec(`INSERT INTO recording_people (recording_id, person_id) VALUES (?1, ?1)`, r); err != nil {
			t.Fatal(err)
		}
	}
	inUse := func(by, want string) {
		t.Helper()
		var used *InUseError
		if err := f.lib.Delete(ctx, by, p.ID); !errors.As(err, &used) || strings.Join(used.Recordings, " ") != want {
			t.Errorf("%s deletes it: %v", by, err)
		}
	}
	over := func(id string) {
		if _, err := f.lib.db.Exec(`UPDATE recordings SET state = 'done', status = 'completed' WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
	}
	inUse(ada, "ada")
	inUse(auth.Admin, "ada ben")
	// One that Ben wants, too, goes on without her. If everybody has their
	// own, she can leave it to him first.
	f.recording(t, "both", channel, "scheduled", t0.Add(time.Hour))
	if _, err := f.lib.db.Exec(`INSERT INTO recording_people (recording_id, person_id) VALUES ('both', 'ada'), ('both', 'ben')`); err != nil {
		t.Fatal(err)
	}
	inUse(ada, "ada")
	f.cfg.Recording.Separate = true
	inUse(ada, "ada both")
	f.cfg.Recording.Separate = false
	over(ada)
	if err := f.lib.Delete(ctx, ada, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.lib.Get(ctx, ada, p.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("Ada still has it: %v", err)
	}
	want(ben, p.ID, "Ben's", "ref", newURL, "", 2)
	want(auth.Admin, p.ID, "Ben's", "ref", newURL, "", 2)
	inUse(ben, "ben both")
	over("both")
	inUse(ben, "ben")
	over(ben)
	f.recording(t, "admin's", channel, "scheduled", t0.Add(time.Hour))
	inUse(ben, "admin's")
	f.cfg.Recording.Separate = true
	inUse(ben, "")
	inUse(auth.Admin, "admin's")
	f.cfg.Recording.Separate = false
	over("admin's")
	if err := f.lib.Delete(ctx, ben, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.lib.Get(ctx, auth.Admin, p.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("nobody has it, but it's there: %v", err)
	}
	// The admin deletes it for all.
	p = add(ada, list("Ada's", plURL, "", 0), true)
	add(ben, list("Ben's", plURL, "", 0), false)
	if err := f.lib.Delete(ctx, auth.Admin, p.ID); err != nil {
		t.Fatal(err)
	}
	if left, err := f.lib.List(ctx, ben, "", 10); err != nil || len(left) != 0 {
		t.Errorf("%v, %v", left, err)
	}
}

// Others' playlists don't exist.
func TestOwnLibrary(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	ada, ben := f.person(t, "ada"), f.person(t, "ben")
	p, _, err := f.lib.Add(ctx, ada, Input{Name: ptr("A"), URL: ptr(plURL), GuideURL: ptr(guideURL)})
	if err != nil {
		t.Fatal(err)
	}
	f.net.set(plURL, list1)
	f.net.set(guideURL, guideBody())
	f.lib.RefreshPlaylist(ctx, p.ID)
	f.lib.RefreshGuide(ctx, p.ID)
	for by, sees := range map[string]bool{ada: true, ben: false, auth.Admin: true} {
		lists, err1 := f.lib.List(ctx, by, "", 10)
		channels, err2 := f.lib.Channels(ctx, by, "", "", 100)
		ofList, err3 := f.lib.Channels(ctx, by, p.ID, "", 100)
		guide, err4 := f.lib.Guide(ctx, by, nil, t0.Add(-24*time.Hour), t0.Add(48*time.Hour), GuideCursor{}, 100)
		if err := errors.Join(err1, err2, err3, err4); err != nil {
			t.Fatal(err)
		}
		if len(lists) > 0 != sees || len(channels) > 0 != sees || len(ofList) > 0 != sees || len(guide) > 0 != sees {
			t.Errorf("%s: %d playlists, %d and %d channels, %d programmes", by, len(lists), len(channels), len(ofList), len(guide))
		}
		for _, c := range f.channels(t, p.ID) {
			if _, err := f.lib.Channel(ctx, by, c.ID); errors.Is(err, ErrNotFound) == sees {
				t.Errorf("%s, a channel: %v", by, err)
			}
			if got, err := f.lib.Guide(ctx, by, []string{c.ID}, t0.Add(-24*time.Hour), t0.Add(48*time.Hour), GuideCursor{}, 100); err != nil || !sees && len(got) > 0 {
				t.Errorf("%s, its guide: %v, %v", by, got, err)
			}
		}
		if _, err := f.lib.Get(ctx, by, p.ID); errors.Is(err, ErrNotFound) == sees {
			t.Errorf("%s: %v", by, err)
		}
		if err := f.lib.RequestRefresh(ctx, by, p.ID); errors.Is(err, ErrNotFound) == sees {
			t.Errorf("%s refreshes it: %v", by, err)
		}
		if _, err := f.lib.Update(ctx, by, p.ID, Input{ConnectionLimit: ptr(1)}); errors.Is(err, ErrNotFound) == sees {
			t.Errorf("%s changes it: %v", by, err)
		}
	}
	if err := f.lib.Delete(ctx, ben, p.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("Ben deletes it: %v", err)
	}
}
