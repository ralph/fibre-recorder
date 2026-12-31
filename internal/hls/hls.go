// Package hls parses HLS playlists (RFC 8216): what a recorder needs from a
// master playlist (variants, audio renditions) and a live media playlist.
package hls

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ralph/fibre-recorder/internal/weburl"
)

// Caps on what a playlist may hold.
const (
	MaxSegments = 50_000 // a day of 2 s segments in an EVENT playlist is 43,200
	maxEntries  = 1_000  // variants, and renditions of a kind
	maxURL      = 8192
	maxDuration = time.Hour // of one segment
)

var (
	// ErrNotHLS is a body that isn't a playlist, e.g. an error page.
	ErrNotHLS = errors.New("not an HLS playlist")
	// ErrUnsupported is a playlist that uses a feature we don't support.
	ErrUnsupported = errors.New("unsupported HLS playlist")
	// ErrTooBig is a playlist over MaxSegments or maxEntries.
	ErrTooBig = errors.New("the HLS playlist has too many entries")
)

// Playlist is either a master playlist (Master set) or a media playlist.
type Playlist struct {
	Master *Master
	Media  *Media
	base   *url.URL
}

// URL resolves a URI from the playlist; "" if it isn't an http or https
// URL. URIs are kept as written and resolved on use: a long base URL would
// otherwise multiply the size of a playlist of short ones.
func (p *Playlist) URL(uri string) string { return weburl.Abs(uri, p.base, maxURL) }

// Master lists the variants of a stream, their separate audio and their
// subtitles.
type Master struct {
	Variants  []Variant
	Audio     []Rendition
	Subtitles []Rendition
}

// Variant is one quality of the stream.
type Variant struct {
	URI           string
	Bandwidth     int64
	Width, Height int // 0: not given
	Codecs        string
	AudioGroup    string // Rendition.Group; "" without separate audio
	SubtitleGroup string // the same for subtitles
}

// Rendition is one audio or subtitle track. Audio without a URI is inside
// the variant.
type Rendition struct {
	Group, Name, Language string
	Default, Autoselect   bool
	Forced                bool   // subtitles
	Characteristics       string // e.g. for the hard of hearing
	URI                   string
}

// Media is a media playlist: a window of segments on a live stream.
type Media struct {
	Target   time.Duration
	Sequence int64 // the media sequence number of Segments[0]
	Ended    bool  // EXT-X-ENDLIST: no more segments will come
	Segments []Segment
}

// Segment is one piece of media.
type Segment struct {
	URI           string
	Range         Range // zero: the whole resource, or a range that makes no sense
	Map           Map   // fMP4 init section; zero: none
	Duration      time.Duration
	Discontinuity bool
	Encrypted     bool
}

// Range is a part of a resource. Length 0 means all of it.
type Range struct{ Offset, Length int64 }

// Map is an EXT-X-MAP: where the init section is.
type Map struct {
	URI       string
	Range     Range
	Encrypted bool
}

// IsPlaylist reports whether a body that starts with head is an HLS
// playlist (after a byte order mark or blank lines).
func IsPlaylist(head []byte) bool {
	head = bytes.TrimLeft(bytes.TrimPrefix(head, []byte("\ufeff")), " \t\r\n")
	return bytes.HasPrefix(head, []byte("#EXTM3U"))
}

// Parse reads a playlist that came from base. The caller caps r. It is as
// lenient as players are: unknown tags and malformed optional values are
// skipped. Errors never quote the playlist.
func Parse(r io.Reader, base *url.URL) (*Playlist, error) {
	body, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	if !IsPlaylist(body) {
		return nil, ErrNotHLS
	}
	var (
		master  Master
		media   Media
		isMedia bool
		variant *Variant // from EXT-X-STREAM-INF, waiting for its URI
		next    Segment  // tags collected for the next segment
		method  string   // of EXT-X-KEY
		rng     string   // EXT-X-BYTERANGE of the next segment
		prev    Segment
	)
	media.Segments = make([]Segment, 0, min(MaxSegments, bytes.Count(body, []byte("#EXTINF"))))
	for line := range strings.Lines(string(body)) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if line[0] != '#' {
			if variant != nil {
				variant.URI = line
				if len(master.Variants) >= maxEntries {
					return nil, ErrTooBig
				}
				master.Variants, variant = append(master.Variants, *variant), nil
				continue
			}
			if len(media.Segments) >= MaxSegments {
				return nil, ErrTooBig
			}
			isMedia = true
			s := next
			s.URI = line
			if rng != "" {
				// Without an offset the range follows the previous one.
				var after int64
				if prev.URI == line && prev.Range.Length > 0 {
					after = prev.Range.Offset + prev.Range.Length
				}
				s.Range, _ = parseRange(rng, after)
			}
			media.Segments = append(media.Segments, s)
			prev, rng = s, ""
			next = Segment{Map: s.Map, Encrypted: s.Encrypted} // these two apply until changed
			continue
		}
		tag, value, _ := strings.Cut(line, ":")
		switch tag {
		case "#EXT-X-STREAM-INF":
			a := parseAttrs(value)
			variant = &Variant{Codecs: a["CODECS"], AudioGroup: a["AUDIO"], SubtitleGroup: a["SUBTITLES"]}
			variant.Bandwidth, _ = strconv.ParseInt(a["BANDWIDTH"], 10, 64)
			if w, h, ok := strings.Cut(strings.ToLower(a["RESOLUTION"]), "x"); ok {
				variant.Width, _ = strconv.Atoi(w)
				variant.Height, _ = strconv.Atoi(h)
			}
		case "#EXT-X-MEDIA":
			a := parseAttrs(value)
			list := &master.Audio
			switch a["TYPE"] {
			case "AUDIO":
			case "SUBTITLES":
				list = &master.Subtitles
			default:
				continue
			}
			if len(*list) >= maxEntries {
				if list == &master.Subtitles {
					continue // a recording never fails for them
				}
				return nil, ErrTooBig
			}
			*list = append(*list, Rendition{
				Group: a["GROUP-ID"], Name: a["NAME"], Language: a["LANGUAGE"], URI: a["URI"],
				Default: a["DEFAULT"] == "YES", Autoselect: a["AUTOSELECT"] == "YES",
				Forced: a["FORCED"] == "YES", Characteristics: a["CHARACTERISTICS"],
			})
		case "#EXT-X-MEDIA-SEQUENCE":
			media.Sequence, _ = strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		case "#EXT-X-TARGETDURATION":
			isMedia = true
			media.Target = parseSeconds(value)
		case "#EXTINF":
			d, _, _ := strings.Cut(value, ",")
			next.Duration = parseSeconds(d)
		case "#EXT-X-BYTERANGE":
			rng = value
		case "#EXT-X-DISCONTINUITY":
			next.Discontinuity = true
		case "#EXT-X-KEY":
			method = parseAttrs(value)["METHOD"]
			next.Encrypted = method != "NONE"
		case "#EXT-X-MAP":
			a := parseAttrs(value)
			next.Map = Map{URI: a["URI"], Encrypted: method == "AES-128"} // SAMPLE-AES leaves it clear
			if r := a["BYTERANGE"]; r != "" {
				var ok bool
				if next.Map.Range, ok = parseRange(r, 0); !ok {
					return nil, fmt.Errorf("%w: bad EXT-X-MAP range", ErrUnsupported)
				}
			}
		case "#EXT-X-DEFINE":
			return nil, fmt.Errorf("%w: it uses variables (EXT-X-DEFINE)", ErrUnsupported)
		case "#EXT-X-ENDLIST":
			isMedia, media.Ended = true, true
		}
	}
	p := &Playlist{base: base}
	switch {
	case len(master.Variants) > 0:
		p.Master = &master
	case isMedia:
		p.Media = &media
	default:
		return nil, ErrNotHLS
	}
	return p, nil
}

// parseRange reads "length[@offset]".
func parseRange(s string, after int64) (Range, bool) {
	l, o, hasOffset := strings.Cut(strings.TrimSpace(s), "@")
	r := Range{Offset: after}
	var err error
	if r.Length, err = strconv.ParseInt(l, 10, 64); err != nil || r.Length <= 0 {
		return Range{}, false
	}
	if hasOffset {
		if r.Offset, err = strconv.ParseInt(o, 10, 64); err != nil || r.Offset < 0 {
			return Range{}, false
		}
	}
	if r.Offset > math.MaxInt64-r.Length {
		return Range{}, false
	}
	return r, true
}

// parseSeconds reads a decimal number of seconds; 0 if it makes no sense.
func parseSeconds(s string) time.Duration {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || !(f > 0) {
		return 0
	}
	if f > maxDuration.Seconds() {
		return maxDuration
	}
	return time.Duration(f * float64(time.Second))
}

// parseAttrs reads an attribute list: NAME=value,NAME="quoted, value".
func parseAttrs(s string) map[string]string {
	out := map[string]string{}
	for s != "" {
		name, rest, ok := strings.Cut(s, "=")
		if !ok {
			break
		}
		var value string
		if quoted, isQuoted := strings.CutPrefix(rest, `"`); isQuoted {
			value, rest, _ = strings.Cut(quoted, `"`)
			_, s, _ = strings.Cut(rest, ",")
		} else {
			value, s, _ = strings.Cut(rest, ",")
		}
		out[strings.TrimSpace(name)] = strings.TrimSpace(value)
	}
	return out
}
