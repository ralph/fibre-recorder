package ffmpeg

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fibre-recorder/internal/testutil/streams"
)

// serveHLS serves media as a finished HLS stream, with segments that end
// in .seg as some providers' do, and a master playlist for it, whose URL it
// returns.
func serveHLS(t *testing.T, m streams.Media) string {
	t.Helper()
	return serveHLSTo(t, m, nil)
}

// serveHLSTo is serveHLS, and sends the User-Agent of each segment request
// to agents, if that isn't nil.
func serveHLSTo(t *testing.T, m streams.Media, agents chan<- string) string {
	t.Helper()
	dir := t.TempDir()
	list := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n"
	for i, s := range m.HLS(t) {
		name := fmt.Sprintf("%d.seg", i)
		if err := os.WriteFile(filepath.Join(dir, name), s.Data, 0o600); err != nil {
			t.Fatal(err)
		}
		list += fmt.Sprintf("#EXTINF:%.3f,\n%s?token=secret\n", s.Duration.Seconds(), name)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.m3u8"), []byte(list+"#EXT-X-ENDLIST\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	files := http.FileServer(http.Dir(dir))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if agents != nil && strings.HasSuffix(r.URL.Path, ".seg") {
			select {
			case agents <- r.UserAgent() + " " + r.Referer():
			default:
			}
		}
		files.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	master := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n" + srv.URL + "/index.m3u8?token=secret\n"
	if err := os.WriteFile(filepath.Join(dir, "master.m3u8"), []byte(master), 0o600); err != nil {
		t.Fatal(err)
	}
	return srv.URL + "/master.m3u8"
}

func cutPlaylist(t *testing.T, tools *Tools, master string) (Cutter, string) {
	t.Helper()
	dir := t.TempDir()
	c, err := tools.Cut(dir, CutStreams{URL: master, Header: http.Header{"User-Agent": {"test"}, "Referer": {"http://tv.example/"}}})
	if err != nil {
		t.Fatal(err)
	}
	return c, dir
}

func TestCutPlaylist(t *testing.T) {
	tools := tools(t)
	agents := make(chan string, 1)
	c, dir := cutPlaylist(t, tools, serveHLSTo(t, streams.Media{Length: 6 * time.Second}, agents))
	select {
	case <-c.Done():
	case <-time.After(30 * time.Second):
		t.Fatal("ffmpeg didn't come to the end of the stream")
	}
	if err := c.Err(); err != ErrExited && !strings.Contains(fmt.Sprint(err), ErrExited.Error()) {
		t.Fatalf("ended with %v", err)
	}
	if strings.Contains(c.Err().Error(), "secret") {
		t.Errorf("the error has the address: %v", c.Err())
	}
	if got := <-agents; got != "test http://tv.example/" {
		t.Errorf("a segment came with %q", got)
	}
	pieces, err := c.Pieces()
	if err != nil || len(pieces) < 5 {
		t.Fatalf("%d pieces, %v", len(pieces), err)
	}
	media, err := os.ReadFile(filepath.Join(dir, pieces[1].Name))
	if err != nil {
		t.Fatal(err)
	}
	if got := streams.Tracks(t, media); got != "h264 320 aac 2" {
		t.Errorf("pieces with %q", got)
	}
}

func TestCutPlaylistFinish(t *testing.T) {
	tools := tools(t)
	c, _ := cutPlaylist(t, tools, serveHLS(t, streams.Media{Length: 20 * time.Second}))
	c.Finish()
	select {
	case <-c.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("ffmpeg didn't stop")
	}
	if err := c.Err(); err != nil {
		t.Errorf("stopped with %v", err)
	}
}

func TestRedact(t *testing.T) {
	got := redact("[hls @ 0x1] Error when loading first segment 'https://tv.example/live/1.ts?token=x' and http://ada:pw@tv.example:8080/a b")
	want := "[hls @ 0x1] Error when loading first segment 'https://tv.example/•••' and http://tv.example:8080/••• b"
	if got != want {
		t.Errorf("%q", got)
	}
}
