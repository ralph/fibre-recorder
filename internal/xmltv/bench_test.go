package xmltv

import (
	"fmt"
	"strings"
	"testing"
)

// BenchmarkParse reads a guide of which a tenth of the channels, or all, are
// wanted.
func BenchmarkParse(b *testing.B) {
	var s strings.Builder
	s.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<tv>\n")
	for c := range 100 {
		fmt.Fprintf(&s, "<channel id=\"ch%d.example\"><display-name lang=\"de\">Channel %d HD</display-name></channel>\n", c, c)
	}
	for c := range 100 {
		for p := range 40 {
			fmt.Fprintf(&s, "  <programme start=\"202612%02d%02d0000 +0100\" stop=\"202612%02d%02d4500 +0100\" channel=\"ch%d.example\">\n    <title lang=\"de\">Programme %d &amp; more</title>\n    <sub-title lang=\"de\">Für Freunde</sub-title>\n    <desc lang=\"de\">%s</desc>\n    <category lang=\"de\">News</category>\n    <episode-num system=\"xmltv_ns\">1.%d.0/1</episode-num>\n    <icon src=\"http://img.example.invalid/%d.jpg\"/>\n  </programme>\n",
				10+p/24, p%24, 10+p/24, p%24, c, p, strings.TrimSpace(strings.Repeat("Ein längerer Text über die Sendung. ", 8)), p%20, p)
		}
	}
	s.WriteString("</tv>\n")
	guide := s.String()
	for _, all := range []bool{false, true} {
		b.Run(fmt.Sprintf("all=%v", all), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(guide)))
			for b.Loop() {
				n := 0
				err := Parse(strings.NewReader(guide), Handler{
					Wanted:    func(c string) bool { return all || strings.HasSuffix(c, "0.example") },
					Programme: func(Programme) error { n++; return nil },
				})
				if err != nil || n == 0 {
					b.Fatal(n, err)
				}
			}
		})
	}
}
