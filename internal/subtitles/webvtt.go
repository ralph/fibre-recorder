// Package subtitles reads the WebVTT subtitles that come with an HLS stream
// and writes them for a recording. It moves cues in time and leaves their
// text alone (decision 56): ffmpeg ignores the clock that HLS gives them,
// and when it reads them, a subtitle server that hangs stops the picture.
package subtitles

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ErrNotWebVTT is a file that isn't WebVTT, e.g. an error page or TTML.
var ErrNotWebVTT = errors.New("not WebVTT")

// Cue is a text and when it's shown.
type Cue struct {
	Start, End time.Duration
	Settings   string // where, e.g. "line:80% align:center"
	Text       string // lines, with their tags
}

// File is a WebVTT file, or a segment of one.
type File struct {
	Style string // its STYLE and REGION blocks
	Cues  []Cue
}

const (
	maxCue = 4_000 // bytes of one text
	// maxStyle is the most bytes of STYLE and REGION blocks.
	maxStyle = 16_000
)

// Parse reads WebVTT. With X-TIMESTAMP-MAP (RFC 8216, 3.5), the cues' times
// are on the stream's clock. Like players, it skips what makes no sense.
func Parse(body []byte) (*File, error) {
	text := strings.NewReplacer("\r\n", "\n", "\r", "\n", "\x00", "\ufffd").Replace(string(bytes.TrimPrefix(body, []byte("\ufeff"))))
	head, rest, _ := strings.Cut(text, "\n")
	if after, ok := strings.CutPrefix(head, "WEBVTT"); !ok || after != "" && after[0] != ' ' && after[0] != '\t' {
		return nil, ErrNotWebVTT
	}
	f, shift := &File{}, time.Duration(0)
	for block := range blocks(rest) {
		if block.first {
			for _, l := range block.lines {
				if v, ok := strings.CutPrefix(l, "X-TIMESTAMP-MAP="); ok {
					var err error
					if shift, err = parseMap(v); err != nil {
						return nil, err
					}
				}
			}
			// Some leave no blank line between the header and a cue.
			i := slices.IndexFunc(block.lines, func(l string) bool { return strings.Contains(l, "-->") })
			if i < 0 {
				continue
			}
			block.lines = block.lines[i:]
		}
		if kind := strings.TrimSpace(block.lines[0]); kind == "STYLE" || kind == "REGION" {
			if s := strings.Join(block.lines, "\n") + "\n\n"; len(f.Style)+len(s) <= maxStyle {
				f.Style += s
			}
			continue
		}
		i := 0
		if !strings.Contains(block.lines[0], "-->") {
			i = 1 // its name, or a NOTE
		}
		if i >= len(block.lines) {
			continue
		}
		c, ok := parseTimes(block.lines[i])
		c.Text = strings.Join(block.lines[i+1:], "\n")
		if !ok || c.Text == "" || len(c.Text) > maxCue {
			continue
		}
		c.Start, c.End = c.Start+shift, c.End+shift
		// They would keep the whole file in memory.
		c.Text, c.Settings = strings.Clone(c.Text), strings.Clone(c.Settings)
		f.Cues = append(f.Cues, c)
	}
	return f, nil
}

// block is a run of lines that aren't blank.
type block struct {
	lines []string
	first bool // it follows the first line directly: the header
}

func blocks(s string) func(func(block) bool) {
	return func(yield func(block) bool) {
		b := block{first: true}
		for l := range strings.SplitSeq(s, "\n") {
			if l != "" {
				b.lines = append(b.lines, l)
				continue
			}
			if len(b.lines) > 0 && !yield(b) {
				return
			}
			b = block{}
		}
		if len(b.lines) > 0 {
			yield(b)
		}
	}
}

// parseMap reads "LOCAL:00:00:00.000,MPEGTS:900000", in either order, and
// returns what takes a cue's time to the stream's clock.
func parseMap(s string) (time.Duration, error) {
	var local, stream time.Duration
	var ok1, ok2 bool
	for part := range strings.SplitSeq(s, ",") {
		key, value, _ := strings.Cut(strings.TrimSpace(part), ":")
		switch key {
		case "LOCAL":
			local, ok1 = parseTime(value)
		case "MPEGTS":
			n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			stream, ok2 = ticks(n%(1<<33)), err == nil && n >= 0
		}
	}
	if !ok1 || !ok2 {
		return 0, errors.New("a bad X-TIMESTAMP-MAP")
	}
	return stream - local, nil
}

// ticks is a time in units of 1/90000 s.
func ticks(n int64) time.Duration { return time.Duration(n * 100_000 / 9) }

func parseTimes(line string) (c Cue, ok bool) {
	from, rest, _ := strings.Cut(line, "-->")
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return c, false
	}
	var ok1, ok2 bool
	c.Start, ok1 = parseTime(from)
	c.End, ok2 = parseTime(fields[0])
	c.Settings = strings.Join(fields[1:], " ")
	return c, ok1 && ok2 && c.End > c.Start
}

// parseTime reads "[hours:]minutes:seconds.milliseconds".
func parseTime(s string) (time.Duration, bool) {
	whole, frac, ok := strings.Cut(strings.TrimSpace(s), ".")
	parts := strings.Split(whole, ":")
	if !ok || len(frac) != 3 || len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	var n int64
	for _, p := range parts {
		v, err := strconv.ParseUint(p, 10, 31)
		if err != nil || len(p) > 7 {
			return 0, false
		}
		n = n*60 + int64(v)
	}
	ms, err := strconv.ParseUint(frac, 10, 31)
	if err != nil {
		return 0, false
	}
	return time.Duration(n)*time.Second + time.Duration(ms)*time.Millisecond, true
}

// AppendCue writes a cue as WebVTT.
func AppendCue(b []byte, c Cue) []byte {
	b = appendTime(b, c.Start)
	b = append(b, " --> "...)
	b = appendTime(b, c.End)
	if c.Settings != "" {
		b = append(append(b, ' '), c.Settings...)
	}
	b = append(append(b, '\n'), c.Text...)
	return append(b, "\n\n"...)
}

func appendTime(b []byte, d time.Duration) []byte {
	ms := d.Round(time.Millisecond).Milliseconds()
	return fmt.Appendf(b, "%02d:%02d:%02d.%03d", ms/3_600_000, ms/60_000%60, ms/1000%60, ms%1000)
}

// Header is how a file of ours starts. Its times are the media's: the map
// says so to players that would guess.
func Header(style string) []byte {
	return []byte("WEBVTT\nX-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:0\n\n" + style)
}

// Format writes the whole file, with times as Header says.
func (f *File) Format() []byte {
	b := Header(f.Style)
	for _, c := range f.Cues {
		b = AppendCue(b, c)
	}
	return b
}

// Tidy sorts cues and puts together what belongs together: channels cut a
// text in two where their segments end, or send it with each segment that
// it's shown in.
func Tidy(cues []Cue) (out []Cue) {
	const same = 20 * time.Millisecond // rounding
	slices.SortStableFunc(cues, func(a, b Cue) int { return cmp.Compare(a.Start, b.Start) })
	last := map[[2]string]int{} // where the last one with a text is
	for _, c := range cues {
		key := [2]string{c.Text, c.Settings}
		if i, ok := last[key]; ok && c.Start <= out[i].End+same {
			out[i].End = max(out[i].End, c.End)
			continue
		}
		last[key] = len(out)
		out = append(out, c)
	}
	return out
}
