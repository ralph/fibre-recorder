// Package xmltv reads XMLTV guides as a stream: a guide can be hundreds of
// megabytes, so channels and programmes are handed over one by one
// (spec §3, decision 25).
package xmltv

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"fibre-recorder/internal/weburl"
)

// Field caps, in runes. Longer values are cut.
const (
	maxTitle = 300
	maxDesc  = 4000
	maxShort = 100
	maxURL   = 2000
	maxNames = 10 // display names kept per channel
)

// Channel is a guide's <channel>.
type Channel struct {
	ID    string
	Names []string // display names, for matching playlist channels by name
}

// Programme is a guide's <programme>. End is zero when the guide gives no
// stop time; the caller fills it from the channel's next programme.
type Programme struct {
	Channel     string
	Start, End  time.Time
	Title       string
	Subtitle    string
	Description string
	Episode     string // "S01E05", "E05", or the on-screen form
	Category    string
	Image       string // absolute http(s) only
}

// ErrNotXMLTV is a document whose root isn't <tv>.
var ErrNotXMLTV = errors.New("not an XMLTV guide")

// Handler receives what Parse reads. Returning an error stops parsing.
type Handler struct {
	Channel   func(Channel) error
	Programme func(Programme) error
	// Wanted, if set, is asked for each programme's channel attribute
	// before the programme is decoded: most of a large guide is often
	// channels nobody asked for, and skipping them is much cheaper.
	Wanted func(channel string) bool
}

// Parse reads r and calls h for each channel and programme. Elements it
// can't use (a programme without channel, start or title) are skipped.
func Parse(r io.Reader, h Handler) error {
	d := xml.NewDecoder(r)
	d.Strict = false
	d.AutoClose = xml.HTMLAutoClose
	d.Entity = xml.HTMLEntity
	d.CharsetReader = charsetReader
	sawRoot := false
	for {
		tok, err := d.Token()
		if err == io.EOF {
			if !sawRoot {
				return ErrNotXMLTV
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("xmltv: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if !sawRoot {
			if se.Name.Local != "tv" {
				return ErrNotXMLTV
			}
			sawRoot = true
			continue
		}
		switch se.Name.Local {
		case "channel":
			var c xmlChannel
			if err := d.DecodeElement(&c, &se); err != nil {
				return fmt.Errorf("xmltv: %w", err)
			}
			if ch, ok := c.convert(); ok && h.Channel != nil {
				if err := h.Channel(ch); err != nil {
					return err
				}
			}
		case "programme":
			if h.Wanted != nil && !h.Wanted(attr(se, "channel")) {
				if err := d.Skip(); err != nil {
					return fmt.Errorf("xmltv: %w", err)
				}
				continue
			}
			var p xmlProgramme
			if err := d.DecodeElement(&p, &se); err != nil {
				return fmt.Errorf("xmltv: %w", err)
			}
			if pr, ok := p.convert(); ok && h.Programme != nil {
				if err := h.Programme(pr); err != nil {
					return err
				}
			}
		default:
			if err := d.Skip(); err != nil {
				return fmt.Errorf("xmltv: %w", err)
			}
		}
	}
}

func attr(se xml.StartElement, name string) string {
	for _, a := range se.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

type text struct {
	Lang  string `xml:"lang,attr"`
	Value string `xml:",chardata"`
}

type xmlChannel struct {
	ID    string `xml:"id,attr"`
	Names []text `xml:"display-name"`
}

func (c xmlChannel) convert() (Channel, bool) {
	ch := Channel{ID: clean(c.ID, maxShort)}
	for _, n := range c.Names {
		if v := clean(n.Value, maxTitle); v != "" && len(ch.Names) < maxNames {
			ch.Names = append(ch.Names, v)
		}
	}
	return ch, ch.ID != ""
}

type xmlProgramme struct {
	Start    string `xml:"start,attr"`
	Stop     string `xml:"stop,attr"`
	Channel  string `xml:"channel,attr"`
	Titles   []text `xml:"title"`
	Subs     []text `xml:"sub-title"`
	Descs    []text `xml:"desc"`
	Cats     []text `xml:"category"`
	Episodes []struct {
		System string `xml:"system,attr"`
		Value  string `xml:",chardata"`
	} `xml:"episode-num"`
	Icons []struct {
		Src string `xml:"src,attr"`
	} `xml:"icon"`
}

func (p xmlProgramme) convert() (Programme, bool) {
	start, err := ParseTime(p.Start)
	if err != nil {
		return Programme{}, false
	}
	pr := Programme{
		Channel:     clean(p.Channel, maxShort),
		Start:       start,
		Title:       first(p.Titles, maxTitle),
		Subtitle:    first(p.Subs, maxTitle),
		Description: first(p.Descs, maxDesc),
		Category:    first(p.Cats, maxShort),
		Episode:     episode(p),
	}
	if end, err := ParseTime(p.Stop); err == nil && end.After(start) {
		pr.End = end
	}
	for _, ic := range p.Icons {
		if u := absHTTP(ic.Src); u != "" {
			pr.Image = u
			break
		}
	}
	return pr, pr.Channel != "" && pr.Title != ""
}

func first(ts []text, max int) string {
	for _, t := range ts {
		if v := clean(t.Value, max); v != "" {
			return v
		}
	}
	return ""
}

// episode prefers xmltv_ns ("season.episode.part", zero-based, each part
// optionally "n/total") and falls back to the on-screen form.
func episode(p xmlProgramme) string {
	onscreen := ""
	for _, e := range p.Episodes {
		switch strings.ToLower(e.System) {
		case "xmltv_ns":
			parts := strings.Split(strings.ReplaceAll(e.Value, " ", ""), ".")
			if len(parts) < 2 {
				continue
			}
			season, sOK := nsNumber(parts[0])
			ep, eOK := nsNumber(parts[1])
			switch {
			case sOK && eOK:
				return fmt.Sprintf("S%02dE%02d", season+1, ep+1)
			case eOK:
				return fmt.Sprintf("E%02d", ep+1)
			}
		case "onscreen":
			if onscreen == "" {
				onscreen = clean(e.Value, maxShort)
			}
		}
	}
	return onscreen
}

func nsNumber(s string) (int, bool) {
	s, _, _ = strings.Cut(s, "/")
	n, err := strconv.Atoi(s)
	return n, err == nil && n >= 0 && n < 10000
}

// ParseTime reads XMLTV's "YYYYMMDDhhmmss +hhmm". Trailing parts may be
// missing (seconds, minutes, ...); no offset means UTC.
func ParseTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	digits, zone, _ := strings.Cut(s, " ")
	if len(digits) < 8 || len(digits) > 14 || len(digits)%2 != 0 {
		return time.Time{}, fmt.Errorf("bad time %q", s)
	}
	digits += "000000"[:14-len(digits)]
	t, err := time.Parse("20060102150405", digits)
	if err != nil {
		return time.Time{}, fmt.Errorf("bad time %q", s)
	}
	zone = strings.TrimSpace(zone)
	if zone == "" || strings.EqualFold(zone, "UTC") || strings.EqualFold(zone, "GMT") || zone == "Z" {
		return t, nil
	}
	if len(zone) != 5 || (zone[0] != '+' && zone[0] != '-') {
		return time.Time{}, fmt.Errorf("bad time zone %q", zone)
	}
	h, err1 := strconv.Atoi(zone[1:3])
	m, err2 := strconv.Atoi(zone[3:5])
	if err1 != nil || err2 != nil || h > 14 || m > 59 {
		return time.Time{}, fmt.Errorf("bad time zone %q", zone)
	}
	offset := time.Duration(h)*time.Hour + time.Duration(m)*time.Minute
	if zone[0] == '+' {
		offset = -offset
	}
	return t.Add(offset).UTC(), nil
}

// charsetReader handles the one non-UTF-8 encoding guides commonly declare.
func charsetReader(charset string, input io.Reader) (io.Reader, error) {
	switch strings.ToLower(charset) {
	case "utf-8", "utf8", "us-ascii", "ascii":
		return input, nil
	case "iso-8859-1", "latin1", "latin-1", "iso8859-1", "windows-1252", "cp1252":
		return &latin1{r: input}, nil
	}
	return nil, fmt.Errorf("unsupported charset %q", charset)
}

// latin1 turns ISO 8859-1 bytes into UTF-8 (windows-1252 differs only in
// rarely used punctuation).
type latin1 struct {
	r   io.Reader
	in  [4096]byte
	buf []byte // converted, not yet returned
}

func (l *latin1) Read(p []byte) (int, error) {
	if len(l.buf) == 0 {
		n, err := l.r.Read(l.in[:min(len(p)/2+1, len(l.in))])
		l.buf = l.buf[:0]
		for _, b := range l.in[:n] {
			l.buf = utf8.AppendRune(l.buf, rune(b))
		}
		if n == 0 {
			return 0, err
		}
	}
	n := copy(p, l.buf)
	l.buf = l.buf[n:]
	return n, nil
}

func clean(s string, max int) string {
	s = strings.ToValidUTF8(strings.TrimSpace(s), "�")
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > max {
		s = string([]rune(s)[:max])
	}
	return s
}

func absHTTP(s string) string { return weburl.Abs(s, nil, maxURL) }
