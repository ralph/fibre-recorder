package m3u

import (
	"errors"
	"net/url"
	"strings"
	"testing"
)

var base, _ = url.Parse("http://iptv.example.invalid/get.php?username=u&password=p")

const sample = "\xef\xbb\xbf#EXTM3U url-tvg=\"http://iptv.example.invalid/xmltv.php?u=1,http://other.example.invalid/g.xml\" tvg-shift=0\r\n" +
	"#EXTINF:-1 tvg-id=\"one.example\" tvg-name=\"One HD\" tvg-logo=\"https://img.example.invalid/one.png\" tvg-chno=\"1\" group-title=\"News, Info\",One HD\r\n" +
	"#EXTVLCOPT:http-user-agent=Player/2.0\r\n" +
	"#EXTVLCOPT:http-referrer=http://iptv.example.invalid/\r\n" +
	"http://iptv.example.invalid/live/u/p/1.ts\r\n" +
	"\r\n" +
	"#EXTINF:0 tvg-id=two.example group-title=Sport,Two, the second\n" +
	"#EXTGRP:Ignored, group-title wins\n" +
	"/live/u/p/2.m3u8\n" +
	"#EXTINF:-1 tvg-name=\"Three\" tvg-logo=\"logo3.png\",\n" +
	"#EXTGRP:Movies\n" +
	"https://cdn.example.invalid/3.ts\n" +
	"#EXTINF:-1,Four (no URL follows)\n" +
	"#EXTINF:-1,Five\n" +
	"rtmp://iptv.example.invalid/5\n" +
	"#EXTINF:-1,Six\n" +
	"http://iptv.example.invalid/6.ts\n"

func TestParse(t *testing.T) {
	p, err := Parse(strings.NewReader(sample), base)
	if err != nil {
		t.Fatal(err)
	}
	if p.GuideURL != "http://iptv.example.invalid/xmltv.php?u=1" {
		t.Errorf("guide URL %q", p.GuideURL)
	}
	want := []Entry{
		{Name: "One HD", Number: "1", Group: "News, Info", Logo: "https://img.example.invalid/one.png", TvgID: "one.example", TvgName: "One HD",
			URL: "http://iptv.example.invalid/live/u/p/1.ts", UserAgent: "Player/2.0", Referrer: "http://iptv.example.invalid/"},
		{Name: "Two, the second", Group: "Sport", TvgID: "two.example", URL: "http://iptv.example.invalid/live/u/p/2.m3u8"},
		{Name: "Three", Group: "Movies", TvgName: "Three", URL: "https://cdn.example.invalid/3.ts"},
		{Name: "Six", URL: "http://iptv.example.invalid/6.ts"},
	}
	if len(p.Entries) != len(want) {
		t.Fatalf("%d entries, want %d: %+v", len(p.Entries), len(want), p.Entries)
	}
	for i := range want {
		if p.Entries[i] != want[i] {
			t.Errorf("entry %d:\n got %+v\nwant %+v", i, p.Entries[i], want[i])
		}
	}
}

func TestNotM3U(t *testing.T) {
	for _, body := range []string{"", "<html><body>Account expired</body></html>", "http://iptv.example.invalid/1.ts\n"} {
		if _, err := Parse(strings.NewReader(body), base); !errors.Is(err, ErrNotM3U) {
			t.Errorf("%q: %v, want ErrNotM3U", body, err)
		}
	}
	p, err := Parse(strings.NewReader("#EXTM3U\n"), base)
	if err != nil || len(p.Entries) != 0 {
		t.Errorf("empty playlist: %v, %v", p, err)
	}
}

func TestLongLinesAndJunk(t *testing.T) {
	body := "#EXTM3U\n#EXTINF:-1 tvg-logo=\"data:image/png;base64," + strings.Repeat("A", MaxLine*2) + "\",Skipped\n" +
		"http://iptv.example.invalid/skipped.ts\n" +
		"#EXTINF:-1 tvg-id=\"x\x00y\" ,Name\twith\x01control\xff\n" +
		"http://iptv.example.invalid/ok.ts\n"
	p, err := Parse(strings.NewReader(body), base)
	if err != nil {
		t.Fatal(err)
	}
	// The overlong #EXTINF is skipped, so its URL stands alone and gets a made-up name.
	if len(p.Entries) != 2 || p.Entries[0].Name != "Channel 1" || p.Entries[1].Name != "Namewithcontrol\uFFFD" || p.Entries[1].TvgID != "xy" {
		t.Errorf("%+v", p.Entries)
	}
}

func TestNameFallbacks(t *testing.T) {
	body := "#EXTM3U\nhttp://iptv.example.invalid/a.ts\n#EXTINF:-1 tvg-id=\"b.example\",\nhttp://iptv.example.invalid/b.ts\n" +
		"#EXTINF:-1 tvg-id=\"c.example\" tvg-name=\"C\",\nhttp://iptv.example.invalid/c.ts\n"
	p, err := Parse(strings.NewReader(body), base)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range p.Entries {
		names = append(names, e.Name)
	}
	if got := strings.Join(names, "|"); got != "Channel 1|b.example|C" || !p.Entries[0].NumberedName || p.Entries[1].NumberedName {
		t.Errorf("names %s", got)
	}
}

func TestFieldCaps(t *testing.T) {
	body := "#EXTM3U\n#EXTINF:-1," + strings.Repeat("ä", 500) + "\nhttp://iptv.example.invalid/" + strings.Repeat("x", 5000) + "\n"
	p, _ := Parse(strings.NewReader(body), base)
	if len(p.Entries) != 0 {
		t.Errorf("an overlong URL was kept")
	}
	body = "#EXTM3U\n#EXTINF:-1," + strings.Repeat("ä", 500) + "\nhttp://iptv.example.invalid/1.ts\n"
	p, _ = Parse(strings.NewReader(body), base)
	if n := len([]rune(p.Entries[0].Name)); n != maxName {
		t.Errorf("name has %d runes, want %d", n, maxName)
	}
}

func FuzzParse(f *testing.F) {
	f.Add(sample)
	f.Add("#EXTM3U\n#EXTINF:-1 a=\"b,c\" d=e,Name\nhttp://x.example.invalid/\n")
	f.Add("#EXTINF:\"\n#EXTVLCOPT:=\n")
	f.Fuzz(func(t *testing.T, body string) {
		p, err := Parse(strings.NewReader(body), base)
		if err != nil {
			return
		}
		for _, e := range p.Entries {
			u, err := url.Parse(e.URL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				t.Fatalf("entry URL %q is not absolute http(s)", e.URL)
			}
			if e.Name == "" || len([]rune(e.Name)) > maxName || strings.ContainsAny(e.Name, "\x00\n\r") {
				t.Fatalf("name %q", e.Name)
			}
		}
	})
}

func TestTooBig(t *testing.T) {
	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	for range MaxEntries + 1 {
		b.WriteString("a\n")
	}
	if _, err := Parse(strings.NewReader(b.String()), base); !errors.Is(err, ErrTooBig) {
		t.Errorf("%v", err)
	}
	long, _ := url.Parse("http://iptv.example.invalid/" + strings.Repeat("d/", 1900))
	b.Reset()
	b.WriteString("#EXTM3U\n")
	for range 40_000 { // 40k short lines, each resolving to about 3.8 KB
		b.WriteString("a\n")
	}
	if _, err := Parse(strings.NewReader(b.String()), long); !errors.Is(err, ErrTooBig) {
		t.Errorf("resolved size: %v", err)
	}
}

func TestTextLineIsNotAURL(t *testing.T) {
	p, err := Parse(strings.NewReader("#EXTM3U\nSubscription expired\n"), base)
	if err != nil || len(p.Entries) != 0 {
		t.Errorf("%+v %v", p, err)
	}
}
