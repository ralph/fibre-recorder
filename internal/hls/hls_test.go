package hls

import (
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"
)

var base, _ = url.Parse("http://iptv.example.invalid/live/ch1/index.m3u8?token=t")

func parse(t *testing.T, body string) *Playlist {
	t.Helper()
	p, err := Parse(strings.NewReader(body), base)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestMaster(t *testing.T) {
	p := parse(t, "\ufeff#EXTM3U\r\n"+`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Main, stereo",LANGUAGE="de",DEFAULT=YES,AUTOSELECT=YES,URI="audio/de.m3u8"
#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="Deutsch",LANGUAGE="de",FORCED=YES,CHARACTERISTICS="public.accessibility.describes-music-and-sound",URI="subs.m3u8"
#EXT-X-MEDIA:TYPE=CLOSED-CAPTIONS,GROUP-ID="cc",NAME="CC",INSTREAM-ID="CC1"
#EXT-X-STREAM-INF:BANDWIDTH=5000000,RESOLUTION=1920x1080,CODECS="avc1.640028,mp4a.40.2",AUDIO="aud",SUBTITLES="subs"
hd.m3u8
#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=100000,URI="iframes.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=100000
/radio.m3u8
`)
	if p.Media != nil || len(p.Master.Variants) != 2 || len(p.Master.Audio) != 1 || len(p.Master.Subtitles) != 1 {
		t.Fatalf("%+v", p.Master)
	}
	if v := p.Master.Variants[0]; v != (Variant{URI: "hd.m3u8", Bandwidth: 5000000, Width: 1920, Height: 1080, Codecs: "avc1.640028,mp4a.40.2", AudioGroup: "aud", SubtitleGroup: "subs"}) {
		t.Errorf("%+v", v)
	}
	if a := p.Master.Audio[0]; a != (Rendition{Group: "aud", Name: "Main, stereo", Language: "de", Default: true, Autoselect: true, URI: "audio/de.m3u8"}) {
		t.Errorf("%+v", a)
	}
	if s := p.Master.Subtitles[0]; s != (Rendition{Group: "subs", Name: "Deutsch", Language: "de", Forced: true, Characteristics: "public.accessibility.describes-music-and-sound", URI: "subs.m3u8"}) {
		t.Errorf("%+v", s)
	}
	if u := p.URL("hd.m3u8"); u != "http://iptv.example.invalid/live/ch1/hd.m3u8" {
		t.Errorf("%s", u)
	}
	if u := p.URL("file:///etc/passwd"); u != "" {
		t.Errorf("%s", u)
	}
}

func TestMedia(t *testing.T) {
	p := parse(t, `#EXTM3U
#EXT-X-TARGETDURATION:6
#EXT-X-MEDIA-SEQUENCE:41
#EXT-X-MAP:URI="init1.mp4",BYTERANGE="800@0"
#EXTINF:6.0,
#EXT-X-BYTERANGE:1000@800
all.mp4
#EXT-X-PROGRAM-DATE-TIME:2026-12-13T20:00:06.500+0100
#EXTINF:6,title
#EXT-X-BYTERANGE:2000
all.mp4
#EXTINF:5.5,
#EXT-X-GAP
gone.mp4
#EXT-X-DISCONTINUITY
#EXT-X-MAP:URI="init2.mp4"
#EXT-X-KEY:METHOD=AES-128,URI="key"
#EXTINF:6,
b.mp4
#EXT-X-KEY:METHOD=NONE
#EXTINF:6,
c.mp4
`)
	m := p.Media
	if m.Target != 6*time.Second || m.Sequence != 41 || m.Ended || len(m.Segments) != 5 {
		t.Fatalf("%+v", m)
	}
	map1, map2 := Map{URI: "init1.mp4", Range: Range{0, 800}}, Map{URI: "init2.mp4"}
	want := []Segment{
		{URI: "all.mp4", Range: Range{800, 1000}, Map: map1, Duration: 6 * time.Second},
		{URI: "all.mp4", Range: Range{1800, 2000}, Map: map1, Duration: 6 * time.Second},
		{URI: "gone.mp4", Map: map1, Duration: 5500 * time.Millisecond},
		{URI: "b.mp4", Map: map2, Duration: 6 * time.Second, Discontinuity: true, Encrypted: true},
		{URI: "c.mp4", Map: map2, Duration: 6 * time.Second},
	}
	for i, s := range m.Segments {
		if s != want[i] {
			t.Errorf("segment %d:\n got %+v\nwant %+v", i, s, want[i])
		}
	}
}

func TestEnded(t *testing.T) {
	if m := parse(t, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\na.ts\n#EXT-X-ENDLIST\n").Media; !m.Ended || len(m.Segments) != 1 {
		t.Errorf("%+v", m)
	}
	// A live playlist may be empty before its first segment.
	if m := parse(t, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n").Media; m == nil || len(m.Segments) != 0 {
		t.Errorf("%+v", m)
	}
}

func TestRefused(t *testing.T) {
	for body, want := range map[string]error{
		"<html>expired</html>": ErrNotHLS,
		"":                     ErrNotHLS,
		"#EXTM3U\n":            ErrNotHLS,
		"#EXTM3U\n#EXT-X-DEFINE:NAME=\"x\",VALUE=\"secret\"":  ErrUnsupported,
		"#EXTM3U\n#EXT-X-MAP:URI=\"i\",BYTERANGE=\"-1@0\"\na": ErrUnsupported,
		"#EXTM3U\n" + strings.Repeat("a\n", MaxSegments+1):    ErrTooBig,
	} {
		_, err := Parse(strings.NewReader(body), base)
		if !errors.Is(err, want) {
			t.Errorf("%.40q: %v, want %v", body, err, want)
		}
		if err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("quotes the playlist: %v", err)
		}
	}
}

// The key applies to init sections after it, whatever comes before the
// first segment.
func TestEncryptedInitSection(t *testing.T) {
	for method, want := range map[string]bool{"AES-128": true, "SAMPLE-AES": false, "NONE": false} {
		m := parse(t, "#EXTM3U\n#EXT-X-KEY:METHOD="+method+",URI=\"k\"\n#EXT-X-MAP:URI=\"i\"\n#EXT-X-KEY:METHOD=NONE\n#EXTINF:2,\na.m4s\n").Media
		if s := m.Segments[0]; s.Map.Encrypted != want || s.Encrypted {
			t.Errorf("%s: %+v", method, s)
		}
	}
}

func TestHostileNumbers(t *testing.T) {
	m := parse(t, `#EXTM3U
#EXT-X-MEDIA-SEQUENCE:9223372036854775807
#EXT-X-TARGETDURATION:1e300
#EXTINF:NaN,
#EXT-X-BYTERANGE:9223372036854775807@9223372036854775807
a.ts
#EXTINF:-5,
b.ts
`).Media
	if m.Target != maxDuration || m.Segments[0].Duration != 0 || m.Segments[0].Range != (Range{}) || m.Segments[1].Duration != 0 {
		t.Errorf("%+v", m)
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1,RESOLUTION=1x1,AUDIO=\"a\"\nv\n#EXT-X-MEDIA:TYPE=AUDIO,URI=\"a\"\n"))
	f.Add([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:5\n#EXT-X-MAP:URI=\"i\",BYTERANGE=\"1@2\"\n#EXT-X-PROGRAM-DATE-TIME:2026-12-13T20:00:00Z\n#EXTINF:6,\n#EXT-X-BYTERANGE:5@6\na\n#EXT-X-DISCONTINUITY\nb\n"))
	f.Fuzz(func(t *testing.T, body []byte) {
		p, err := Parse(strings.NewReader(string(body)), base)
		if err != nil {
			return
		}
		if (p.Master == nil) == (p.Media == nil) {
			t.Fatal("want exactly one of master and media")
		}
		if p.Media == nil {
			return
		}
		for _, s := range p.Media.Segments {
			if s.Duration < 0 || s.Duration > maxDuration || s.Range.Length < 0 || s.Range.Offset < 0 || s.Range.Offset+s.Range.Length < 0 {
				t.Fatalf("%+v", s)
			}
			if u := p.URL(s.URI); u != "" {
				if _, err := url.Parse(u); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
}

// A recording never fails for its subtitles.
func TestManySubtitles(t *testing.T) {
	p := parse(t, "#EXTM3U\n"+strings.Repeat("#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"s\",URI=\"s\"\n", maxEntries+1)+"#EXT-X-STREAM-INF:BANDWIDTH=1\nv\n")
	if len(p.Master.Subtitles) != maxEntries || len(p.Master.Variants) != 1 {
		t.Errorf("%d subtitles", len(p.Master.Subtitles))
	}
}
