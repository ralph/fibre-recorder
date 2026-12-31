package finalize

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ralph/fibre-recorder/internal/ffmpeg"
	"github.com/ralph/fibre-recorder/internal/fsutil"
	"github.com/ralph/fibre-recorder/internal/recorder"
	"github.com/ralph/fibre-recorder/internal/subtitles"
)

// MasterFile is the playlist to play a recording with subtitles from: it
// has the index and them. Without subtitles, there is none.
const MasterFile = "master.m3u8"

// Subtitles are those of one part, in one language.
type Subtitles struct {
	subtitles.Info
	File string `json:"file"`
}

var isSubtitles = regexp.MustCompile(`^(recording|part[0-9]+)(\.[a-z0-9-]+)+\.vtt$|^subtitles(\.[a-z0-9-]+)+\.m3u8$`)

// IsSubtitles reports whether a file in a recording's folder has subtitles,
// or is their playlist, by its name.
func IsSubtitles(name string) bool { return isSubtitles.MatchString(name) }

// joined is a part's runs, and how long each is in the part's file.
type joined struct {
	runs    []recorder.Run
	lengths []time.Duration
}

// track is a subtitle track of the whole recording. Tracks that say the same
// about themselves are told apart by their order.
type track struct {
	subtitles.Info
	nth int
}

// subtitles writes the recording's subtitles: a WebVTT file for each part and
// track, next to the part, a playlist for each track, and the master
// playlist. It lists them in the parts.
func (f *Finalizer) subtitles(dir string, parts []Part, from []joined, layouts []ffmpeg.Layout) error {
	var tracks []track
	cues := make([]map[track][]subtitles.Cue, len(parts))
	styles := make([]map[track]string, len(parts))
	for i, j := range from {
		cues[i], styles[i] = map[track][]subtitles.Cue{}, map[track]string{}
		start := time.Duration(0) // of the run, in the part
		for k, r := range j.runs {
			seen := map[subtitles.Info]int{}
			for _, s := range r.Subtitles {
				t := track{s.Info, seen[s.Info]}
				seen[s.Info]++
				b, err := os.ReadFile(filepath.Join(r.Dir, filepath.Base(s.File)))
				if errors.Is(err, fs.ErrNotExist) {
					continue // it had nothing to show
				}
				if err != nil {
					return err
				}
				file, err := subtitles.Parse(b)
				if err != nil {
					f.Log.Warn("a run's subtitles can't be read", "dir", dir, "run", r.Number, "error", err)
					continue
				}
				styles[i][t] = cmp.Or(styles[i][t], file.Style)
				for _, c := range file.Cues {
					c.Start, c.End = start+c.Start, start+min(c.End, j.lengths[k])
					if c.End > c.Start {
						cues[i][t] = append(cues[i][t], c)
					}
				}
				if len(cues[i][t]) > 0 && !slices.Contains(tracks, t) {
					tracks = append(tracks, t)
				}
			}
			start += j.lengths[k]
		}
	}
	if len(tracks) == 0 {
		return nil
	}

	replace := func(name string, b []byte) error {
		return fsutil.ReplaceDurably(filepath.Join(dir, name), b, fileMode)
	}
	var media strings.Builder // the master's lines for the tracks
	files, names := map[string]bool{}, map[string]bool{}
	for _, t := range tracks {
		suffix := unique(fileSuffix(t.Info), ".", files)
		var list strings.Builder
		longest := 0.0
		for i, p := range parts {
			name := strings.TrimSuffix(p.File, ".mp4") + suffix + ".vtt"
			b := subtitles.Header(styles[i][t])
			for _, c := range tidyCues(cues[i][t]) {
				b = subtitles.AppendCue(b, c)
			}
			if err := replace(name, b); err != nil {
				return err
			}
			parts[i].Subtitles = append(parts[i].Subtitles, Subtitles{t.Info, name})
			if i > 0 {
				list.WriteString("#EXT-X-DISCONTINUITY\n")
			}
			fmt.Fprintf(&list, "#EXTINF:%.6f,\n%s\n", p.Seconds, name)
			longest = max(longest, p.Seconds)
		}
		name := "subtitles" + suffix + ".m3u8"
		if err := replace(name, fmt.Appendf(nil, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n%s#EXT-X-ENDLIST\n",
			int(math.Ceil(longest)), &list)); err != nil {
			return err
		}
		// Off until somebody wants them, or their settings do.
		fmt.Fprintf(&media, "#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"subs\",NAME=\"%s\"", unique(cmp.Or(quoted(t.Name), quoted(t.Language), "Subtitles"), " ", names))
		if l := quoted(t.Language); l != "" {
			fmt.Fprintf(&media, ",LANGUAGE=\"%s\"", l)
		}
		media.WriteString(",DEFAULT=NO,AUTOSELECT=YES")
		if t.Forced {
			media.WriteString(",FORCED=YES")
		}
		if c := quoted(t.Characteristics); c != "" {
			fmt.Fprintf(&media, ",CHARACTERISTICS=\"%s\"", c)
		}
		fmt.Fprintf(&media, ",URI=\"%s\"\n", name)
	}
	return replace(MasterFile, fmt.Appendf(nil, "#EXTM3U\n#EXT-X-VERSION:7\n%s#EXT-X-STREAM-INF:BANDWIDTH=%d,SUBTITLES=\"subs\"\n%s\n", &media, bandwidth(layouts), IndexFile))
}

// bandwidth is the most bits per second of any segment in the index.
func bandwidth(layouts []ffmpeg.Layout) int64 {
	most := 1.0
	for _, l := range layouts {
		for _, s := range segments(l.Fragments) {
			if s.Duration > 0 {
				most = max(most, float64(s.Size*8)/s.Duration.Seconds())
			}
		}
	}
	return int64(math.Ceil(most))
}

// tidyCues sorts cues and puts together what belongs together: channels cut
// a text in two where their segments end, or send it with each segment that
// it's shown in.
func tidyCues(cues []subtitles.Cue) (out []subtitles.Cue) {
	const same = 20 * time.Millisecond // rounding
	slices.SortStableFunc(cues, func(a, b subtitles.Cue) int { return cmp.Compare(a.Start, b.Start) })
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

var noLanguage = regexp.MustCompile(`[^a-z0-9-]`)

// fileSuffix is what players know external subtitles by: ".de",
// ".de.forced".
func fileSuffix(t subtitles.Info) string {
	l := strings.ToLower(t.Language)
	if l == "" || len(l) > 35 || noLanguage.MatchString(l) {
		l = "und"
	}
	if t.Forced {
		l += ".forced"
	}
	return "." + l
}

// unique returns s, or s with a number if that's taken.
func unique(s, sep string, taken map[string]bool) string {
	out := s
	for n := 2; taken[out]; n++ {
		out = fmt.Sprintf("%s%s%d", s, sep, n)
	}
	taken[out] = true
	return out
}

// quoted makes text fit for a quoted string in a playlist.
func quoted(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '"' || r < ' ' || r == 0x7f {
			return -1
		}
		return r
	}, s))
}
