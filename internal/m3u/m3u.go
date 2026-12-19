// Package m3u reads IPTV playlists: lenient about what providers send,
// strict about size (spec §3, decision 25).
package m3u

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/ralph/fibre-recorder/internal/weburl"
)

// Caps on what a playlist may hold once parsed: relative URLs grow when
// resolved, so the 20 MB download cap alone doesn't bound memory.
const (
	MaxEntries = 200_000
	maxBytes   = 128 << 20 // all kept fields together
)

// ErrTooBig is a playlist over MaxEntries or maxBytes.
var ErrTooBig = fmt.Errorf("the playlist has more than %d channels or %d MB of channel data", MaxEntries, maxBytes>>20)

// MaxLine is the longest line kept; longer ones (inline images, junk) are
// skipped, not fatal.
const MaxLine = 64 << 10

// Field caps, in runes. Longer values are cut.
const (
	maxName  = 200
	maxShort = 100  // number, group, tvg-id
	maxURL   = 4096 // stream and logo URLs
)

// Playlist is a parsed M3U file.
type Playlist struct {
	GuideURL string // url-tvg or x-tvg-url from the header, if absolute http(s)
	Entries  []Entry
}

// Entry is one channel.
type Entry struct {
	Name      string // never empty: the title, else tvg-name, tvg-id or "Channel N"
	Number    string // tvg-chno or channel-number
	Group     string // group-title or #EXTGRP
	Logo      string // tvg-logo, if absolute http(s)
	TvgID     string
	TvgName   string
	URL       string // the stream, resolved against the playlist's own URL
	UserAgent string // #EXTVLCOPT:http-user-agent or a user-agent attribute
	Referrer  string // #EXTVLCOPT:http-referrer
	// NumberedName is set when Name is the made-up "Channel N": it changes
	// when entries move, so it must not identify the channel.
	NumberedName bool
}

// ErrNotM3U is a body that has neither an #EXTM3U header nor an #EXTINF line:
// an error page, say. A refresh must not take it as an empty playlist.
var ErrNotM3U = errors.New("not an M3U playlist")

// Parse reads a playlist. base is the playlist's own URL, for relative
// stream URLs. Entries without a usable http(s) URL are dropped.
func Parse(r io.Reader, base *url.URL) (*Playlist, error) {
	p := &Playlist{}
	var cur Entry
	var inEntry, isM3U bool
	size := 0
	lines := newLineReader(r)
	for {
		line, err := lines.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		line = strings.TrimSpace(line)
		upper := strings.ToUpper(line[:min(len(line), len("#EXTVLCOPT:"))]) // enough for every tag below
		switch {
		case line == "":
		case strings.HasPrefix(upper, "#EXTM3U"):
			isM3U = true
			attrs := parseAttrs(line[len("#EXTM3U"):])
			if g := absHTTP(firstOf(attrs, "url-tvg", "x-tvg-url"), nil); g != "" && p.GuideURL == "" {
				p.GuideURL = strings.SplitN(g, ",", 2)[0] // some lists name several guides
			}
		case strings.HasPrefix(upper, "#EXTINF:"):
			isM3U = true
			cur, inEntry = parseExtinf(line[len("#EXTINF:"):]), true
		case strings.HasPrefix(upper, "#EXTGRP:"):
			if cur.Group == "" {
				cur.Group = clean(line[len("#EXTGRP:"):], maxShort)
			}
		case strings.HasPrefix(upper, "#EXTVLCOPT:"):
			k, v, _ := strings.Cut(line[len("#EXTVLCOPT:"):], "=")
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "http-user-agent":
				cur.UserAgent = clean(v, maxName)
			case "http-referrer", "http-referer":
				cur.Referrer = clean(v, maxURL)
			}
		case strings.HasPrefix(line, "#"):
		default:
			if !inEntry && !isM3U {
				continue // a bare URL list without any M3U marker: see below
			}
			cur.URL = absHTTP(line, base)
			if cur.URL != "" {
				// A bare URL list has no names: fall back so every channel has one.
				cur.Name = cmp.Or(cur.Name, cur.TvgName, cur.TvgID)
				if cur.Name == "" {
					cur.Name, cur.NumberedName = fmt.Sprintf("Channel %d", len(p.Entries)+1), true
				}
				size += len(cur.Name) + len(cur.Number) + len(cur.Group) + len(cur.Logo) + len(cur.TvgID) + len(cur.TvgName) +
					len(cur.URL) + len(cur.UserAgent) + len(cur.Referrer)
				if len(p.Entries) >= MaxEntries || size > maxBytes {
					return nil, ErrTooBig
				}
				p.Entries = append(p.Entries, cur)
			}
			cur, inEntry = Entry{}, false
		}
	}
	if !isM3U {
		return nil, ErrNotM3U
	}
	return p, nil
}

// parseExtinf reads `-1 tvg-id="x" group-title="y",Name`.
func parseExtinf(s string) Entry {
	attrPart, name := splitTitle(s)
	a := parseAttrs(attrPart)
	return Entry{
		Name:      clean(name, maxName),
		Number:    clean(firstOf(a, "tvg-chno", "channel-number", "tvg-num"), maxShort),
		Group:     clean(a["group-title"], maxShort),
		Logo:      absHTTP(a["tvg-logo"], nil),
		TvgID:     clean(a["tvg-id"], maxShort),
		TvgName:   clean(a["tvg-name"], maxName),
		UserAgent: clean(firstOf(a, "user-agent", "http-user-agent"), maxName),
	}
}

// splitTitle splits at the first comma outside quotes: attributes before,
// the display name after.
func splitTitle(s string) (attrs, title string) {
	quoted := false
	for i, r := range s {
		switch r {
		case '"':
			quoted = !quoted
		case ',':
			if !quoted {
				return s[:i], s[i+1:]
			}
		}
	}
	return s, ""
}

// parseAttrs reads key="value" pairs (also key=value) and lower-cases keys.
func parseAttrs(s string) map[string]string {
	attrs := map[string]string{}
	for {
		s = strings.TrimLeft(s, " \t")
		eq := strings.IndexByte(s, '=')
		if eq <= 0 {
			return attrs
		}
		key := strings.ToLower(strings.TrimSpace(s[:eq]))
		if i := strings.LastIndexAny(key, " \t"); i >= 0 {
			key = key[i+1:] // the duration (-1) or other junk before the first key
		}
		s = s[eq+1:]
		var val string
		if strings.HasPrefix(s, `"`) {
			end := strings.IndexByte(s[1:], '"')
			if end < 0 {
				val, s = s[1:], ""
			} else {
				val, s = s[1:1+end], s[2+end:]
			}
		} else {
			end := strings.IndexAny(s, " \t")
			if end < 0 {
				end = len(s)
			}
			val, s = s[:end], s[end:]
		}
		if _, seen := attrs[key]; !seen {
			attrs[key] = val
		}
	}
}

func firstOf(attrs map[string]string, keys ...string) string {
	for _, k := range keys {
		if v := attrs[k]; v != "" {
			return v
		}
	}
	return ""
}

// clean trims s, makes it valid UTF-8 without control characters and cuts
// it to max runes.
func clean(s string, max int) string {
	s = strings.ToValidUTF8(strings.TrimSpace(s), "�")
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	if utf8.RuneCountInString(s) > max {
		s = string([]rune(s)[:max])
	}
	return strings.TrimSpace(s)
}

// absHTTP resolves ref against base and keeps it only if it is an absolute
// http or https URL of acceptable length.
func absHTTP(ref string, base *url.URL) string { return weburl.Abs(ref, base, maxURL) }

// lineReader yields lines without their endings, skipping lines longer
// than MaxLine instead of failing.
type lineReader struct {
	r     *bufio.Reader
	first bool
}

func newLineReader(r io.Reader) *lineReader {
	return &lineReader{r: bufio.NewReaderSize(r, 64<<10), first: true}
}

func (l *lineReader) next() (string, error) {
	var buf []byte
	tooLong := false
	for {
		chunk, isPrefix, err := l.r.ReadLine()
		if err != nil {
			if err == io.EOF && len(buf) > 0 && !tooLong {
				return l.finish(buf), nil
			}
			return "", err
		}
		if !tooLong {
			buf = append(buf, chunk...)
			if len(buf) > MaxLine {
				tooLong, buf = true, nil
			}
		}
		if !isPrefix {
			if tooLong {
				tooLong = false
				continue
			}
			return l.finish(buf), nil
		}
	}
}

func (l *lineReader) finish(b []byte) string {
	if l.first {
		b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")) // UTF-8 byte order mark
		l.first = false
	}
	return string(b)
}
