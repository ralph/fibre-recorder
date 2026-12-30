package xmltv

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const sample = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE tv SYSTEM "xmltv.dtd">
<tv generator-info-name="test">
  <channel id="one.example">
    <display-name lang="en">One HD</display-name>
    <display-name>One</display-name>
    <icon src="https://img.example.invalid/one.png"/>
  </channel>
  <channel id=""><display-name>No id</display-name></channel>
  <programme start="20261213200000 +0100" stop="20261213211500 +0100" channel="one.example">
    <title lang="en">News &amp; Weather</title>
    <title lang="de">Nachrichten</title>
    <sub-title>Evening</sub-title>
    <desc>Line one.
      Line   two.</desc>
    <category>News</category>
    <episode-num system="onscreen">Ep. 12</episode-num>
    <episode-num system="xmltv_ns">2 . 11/20 . 0/1</episode-num>
    <icon src="relative.png"/>
    <icon src="https://img.example.invalid/news.jpg"/>
  </programme>
  <programme start="20261213211500 +0100" channel="one.example"><title>No stop</title></programme>
  <programme start="202612132200" stop="202612132300" channel="one.example"><title>Short times, UTC</title><episode-num system="xmltv_ns">.4.</episode-num></programme>
  <programme start="bad" channel="one.example"><title>Bad start</title></programme>
  <programme start="20261213230000 +0000" channel="one.example"><title></title></programme>
  <programme start="20261213230000 +0000" stop="20261213220000 +0000" channel="one.example"><title>Stop before start</title><episode-num system="onscreen">Folge 3</episode-num></programme>
  <unknown><nested>skipped</nested></unknown>
</tv>`

func collect(t *testing.T, body string) ([]Channel, []Programme, error) {
	t.Helper()
	var cs []Channel
	var ps []Programme
	err := Parse(strings.NewReader(body), Handler{
		Channel:   func(c Channel) error { cs = append(cs, c); return nil },
		Programme: func(p Programme) error { ps = append(ps, p); return nil },
	})
	return cs, ps, err
}

func TestParse(t *testing.T) {
	cs, ps, err := collect(t, sample)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 1 || cs[0].ID != "one.example" || strings.Join(cs[0].Names, "|") != "One HD|One" {
		t.Errorf("channels %+v", cs)
	}
	at := func(s string) time.Time { tm, _ := time.Parse(time.RFC3339, s); return tm }
	want := []Programme{
		{Channel: "one.example", Start: at("2026-12-13T19:00:00Z"), End: at("2026-12-13T20:15:00Z"), Title: "News & Weather", Subtitle: "Evening",
			Description: "Line one. Line two.", Category: "News", Episode: "S03E12", Image: "https://img.example.invalid/news.jpg"},
		{Channel: "one.example", Start: at("2026-12-13T20:15:00Z"), Title: "No stop"},
		{Channel: "one.example", Start: at("2026-12-13T22:00:00Z"), End: at("2026-12-13T23:00:00Z"), Title: "Short times, UTC", Episode: "E05"},
		{Channel: "one.example", Start: at("2026-12-13T23:00:00Z"), Title: "Stop before start", Episode: "Folge 3"},
	}
	if len(ps) != len(want) {
		t.Fatalf("%d programmes, want %d: %+v", len(ps), len(want), ps)
	}
	for i := range want {
		if ps[i] != want[i] {
			t.Errorf("programme %d:\n got %+v\nwant %+v", i, ps[i], want[i])
		}
	}
}

func TestParseTime(t *testing.T) {
	cases := map[string]string{
		"20261213200000 +0100": "2026-12-13T19:00:00Z",
		"20261213200000 -0530": "2026-12-14T01:30:00Z",
		"20261213200000":       "2026-12-13T20:00:00Z",
		"202612132000 +0000":   "2026-12-13T20:00:00Z",
		"20261213":             "2026-12-13T00:00:00Z",
		"20261213200000 UTC":   "2026-12-13T20:00:00Z",
	}
	for in, want := range cases {
		got, err := ParseTime(in)
		if err != nil || got.Format(time.RFC3339) != want {
			t.Errorf("ParseTime(%q) = %v, %v; want %s", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "2026", "2026121320000", "20261313200000", "20261213200000 +01", "20261213200000 CET", "20261213200000 +9900"} {
		if _, err := ParseTime(bad); err == nil {
			t.Errorf("ParseTime(%q): no error", bad)
		}
	}
}

func TestLatin1(t *testing.T) {
	body := "<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?><tv><programme start=\"20261213200000\" channel=\"c\"><title>Kr\xfcmel</title></programme></tv>"
	_, ps, err := collect(t, body)
	if err != nil || len(ps) != 1 || ps[0].Title != "Krümel" {
		t.Errorf("%+v, %v", ps, err)
	}
}

func TestNotXMLTV(t *testing.T) {
	for _, body := range []string{"", "<html><body>expired</body></html>", "#EXTM3U\n"} {
		if _, _, err := collect(t, body); !errors.Is(err, ErrNotXMLTV) && err == nil {
			t.Errorf("%q: %v, want an error", body, err)
		}
	}
}

func TestHandlerErrorStops(t *testing.T) {
	stop := errors.New("stop")
	n := 0
	err := Parse(strings.NewReader(sample), Handler{Programme: func(Programme) error { n++; return stop }})
	if !errors.Is(err, stop) || n != 1 {
		t.Errorf("err %v after %d programmes", err, n)
	}
}

func TestWantedSkipsBeforeDecoding(t *testing.T) {
	var got []string
	err := Parse(strings.NewReader(sample+`<!-- trailing -->`), Handler{
		Wanted:    func(c string) bool { return c != "one.example" },
		Programme: func(p Programme) error { got = append(got, p.Title); return nil },
	})
	if err != nil || len(got) != 0 {
		t.Errorf("%v, %v", got, err)
	}
	body := `<tv><programme start="20261213200000" channel="a"><title>A</title></programme>` +
		`<programme start="20261213200000" channel="b"><title>B<sub>nested</sub></title></programme>` +
		`<programme start="20261213210000" channel="a"><title>A2</title></programme></tv>`
	got = nil
	Parse(strings.NewReader(body), Handler{
		Wanted:    func(c string) bool { return c == "a" },
		Programme: func(p Programme) error { got = append(got, p.Title); return nil },
	})
	if strings.Join(got, "|") != "A|A2" {
		t.Errorf("%v", got)
	}
}

func TestLatin1LongInput(t *testing.T) {
	title := strings.Repeat("\xe9", 10000)
	body := "<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?><tv><programme start=\"20261213200000\" channel=\"c\"><title>" + title + "</title></programme></tv>"
	_, ps, err := collect(t, body)
	if err != nil || len(ps) != 1 || ps[0].Title != strings.Repeat("é", maxTitle) {
		t.Errorf("%v %d", err, len(ps))
	}
}

func TestNoEntityExpansionBomb(t *testing.T) {
	body := `<?xml version="1.0"?><!DOCTYPE tv [<!ENTITY a "aaaaaaaaaa"><!ENTITY b "&a;&a;&a;&a;&a;&a;&a;&a;&a;&a;">]>` +
		`<tv><programme start="20261213200000" channel="c"><title>&b;</title></programme></tv>`
	_, ps, _ := collect(t, body)
	for _, p := range ps {
		if strings.Contains(p.Title, "aaaa") {
			t.Errorf("a DTD entity was expanded: %q", p.Title)
		}
	}
}

func FuzzParse(f *testing.F) {
	f.Add(sample)
	f.Add(`<tv><programme start="20261213" stop="2026121" channel="x"><title>t</title></programme></tv>`)
	f.Fuzz(func(t *testing.T, body string) {
		Parse(strings.NewReader(body), Handler{
			Programme: func(p Programme) error {
				if p.Channel == "" || p.Title == "" || p.Start.IsZero() {
					t.Fatalf("incomplete programme %+v", p)
				}
				if !p.End.IsZero() && !p.End.After(p.Start) {
					t.Fatalf("end not after start: %+v", p)
				}
				return nil
			},
		})
	})
}

func TestErrorsNeverQuoteTheGuide(t *testing.T) {
	const secret = "http://u:hunter2@iptv.example.invalid/x"
	for _, body := range []string{
		`<?xml version="1.0" encoding="` + secret + `"?><tv></tv>`,
		`<tv><programme start="1" channel="c"><title>` + secret + `</titel></programme></tv>`,
		`<tv><` + secret + `></tv>`,
		`<tv>&` + secret + `;</tv>`,
	} {
		err := Parse(strings.NewReader(body), Handler{}) // non-strict parsing accepts some of these
		if err != nil && strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%q: %v", body, err)
		}
	}
}

func TestRunLimit(t *testing.T) {
	big := `<tv><programme start="20261213200000" channel="c"><title>t</title><desc>` + strings.Repeat("a", MaxRun+1) + `</desc></programme></tv>`
	if err := Parse(strings.NewReader(big), Handler{}); !errors.Is(err, ErrRunTooLong) {
		t.Errorf("%v", err)
	}
	ok := `<tv><programme start="20261213200000" channel="c"><title>t</title><desc>` + strings.Repeat("a", MaxRun-100) + `</desc></programme></tv>`
	if err := Parse(strings.NewReader(ok), Handler{}); err != nil {
		t.Errorf("%v", err)
	}
}

// A text that isClean lets through is one that the long way wouldn't change.
func FuzzIsClean(f *testing.F) {
	for _, s := range []string{"", " ", "a", "a b", " a", "a ", "a  b", "a\tb", "a\nb", "a\x00b", "a\x7fb", "für", "a\u00a0b", "a\u2003b", "a\u0085b", "\xff", "a\ufffdb", "\u200b", "abcdefgh", "äöüäöüäöü", "äöüß äöü"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		const max = 8
		if !isClean(s, max) {
			return
		}
		if s != strings.Join(strings.Fields(s), " ") || !utf8.ValidString(s) || utf8.RuneCountInString(s) > max ||
			strings.ContainsFunc(s, func(r rune) bool { return r < ' ' || r == 0x7f }) {
			t.Errorf("%q isn't clean", s)
		}
	})
}
