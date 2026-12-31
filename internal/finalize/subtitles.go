package finalize

import (
	"cmp"
	"context"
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

// maxSubtitles is how many bytes of subtitles are read for one recording:
// they are in memory together. An hour in one language has about 100 kB.
const maxSubtitles = 32_000_000

// track is a subtitle track of the whole recording. Tracks that say the same
// about themselves are told apart by their order.
type track struct {
	subtitles.Info
	nth int
}

// addSubtitles puts the recording's subtitles into the folder dir, and returns
// each part's. If that fails, it leaves nothing behind that takes up space.
func (f *Finalizer) addSubtitles(ctx context.Context, work, dir string, parts []joined) ([][]Subtitles, error) {
	defer os.RemoveAll(work)
	if err := os.Mkdir(work, 0o755); err != nil {
		return nil, err
	}
	subs, files, err := f.subtitles(work, parts)
	if err != nil {
		return nil, err
	}
	for i, name := range files { // the master is the last one
		if err := move(ctx, work, dir, name); err != nil {
			for _, name := range files[:i] {
				os.Remove(filepath.Join(dir, name))
			}
			return nil, err
		}
	}
	return subs, nil
}

// subtitles makes the recording's subtitles in the folder work: a WebVTT file
// for each part and track, a playlist for each track, and the master
// playlist. It returns each part's, and the names of all files.
func (f *Finalizer) subtitles(work string, parts []joined) (subs [][]Subtitles, files []string, err error) {
	tracks, texts := f.collect(parts)
	subs = make([][]Subtitles, len(parts))
	if len(tracks) == 0 {
		return subs, nil, nil
	}
	write := func(name string, b []byte) error {
		files = append(files, name)
		return os.WriteFile(filepath.Join(work, name), b, fileMode)
	}
	master := []byte("#EXTM3U\n#EXT-X-VERSION:7\n")
	suffixes, names := map[string]bool{}, map[string]bool{}
	for _, t := range tracks {
		suffix := unique(fileSuffix(t.Info), ".", suffixes)
		file := func(p Part) string { return strings.TrimSuffix(p.File, ".mp4") + suffix + ".vtt" }
		for i, p := range parts {
			text := cmp.Or(texts[i][t], &subtitles.File{}) // each part has a file
			text.Cues = subtitles.Tidy(text.Cues)
			if err := write(file(p.Part), text.Format()); err != nil {
				return nil, nil, err
			}
			subs[i] = append(subs[i], Subtitles{t.Info, file(p.Part)})
		}
		list := "subtitles" + suffix + ".m3u8"
		if err := write(list, playlist("", parts, func(b *strings.Builder, p joined) time.Duration {
			fmt.Fprintf(b, "#EXTINF:%.6f,\n%s\n", p.Seconds, file(p.Part))
			return p.duration()
		})); err != nil {
			return nil, nil, err
		}
		master = appendMedia(master, t.Info, unique(cmp.Or(quoted(t.Name), quoted(t.Language), "Subtitles"), " ", names), list)
	}
	master = fmt.Appendf(master, "#EXT-X-STREAM-INF:BANDWIDTH=%d,SUBTITLES=\"subs\"\n%s\n", bandwidth(parts), IndexFile)
	if err := write(MasterFile, master); err != nil {
		return nil, nil, err
	}
	return subs, files, nil
}

// collect reads the runs' subtitles and puts them on their parts' time. It
// returns the tracks that have any, and each part's.
func (f *Finalizer) collect(parts []joined) (tracks []track, texts []map[track]*subtitles.File) {
	left := int64(maxSubtitles)
	for _, p := range parts {
		of := map[track]*subtitles.File{}
		texts = append(texts, of)
		start := time.Duration(0) // of the run, in the part
		for i, r := range p.runs {
			seen := map[subtitles.Info]int{}
			for _, s := range r.Subtitles {
				t := track{s.Info, seen[s.Info]}
				seen[s.Info]++
				b, err := readUpTo(filepath.Join(r.Dir, filepath.Base(s.File)), left)
				left -= int64(len(b))
				if errors.Is(err, fs.ErrNotExist) {
					continue // it had nothing to show
				}
				var file *subtitles.File
				if err == nil {
					file, err = subtitles.Parse(b)
				}
				if err != nil { // the others may be fine
					f.Log.Warn("a run's subtitles can't be read", "dir", r.Dir, "error", err)
					continue
				}
				if of[t] == nil {
					of[t] = &subtitles.File{}
				}
				of[t].Style = cmp.Or(of[t].Style, file.Style)
				for _, c := range file.Cues {
					c.Start, c.End = start+c.Start, start+min(c.End, p.lengths[i])
					if c.End > c.Start {
						of[t].Cues = append(of[t].Cues, c)
					}
				}
				if len(of[t].Cues) > 0 && !slices.Contains(tracks, t) {
					tracks = append(tracks, t)
				}
			}
			start += p.lengths[i]
		}
	}
	return tracks, texts
}

// readUpTo reads a file that has at most limit bytes.
func readUpTo(path string, limit int64) ([]byte, error) {
	if fi, err := os.Stat(path); err != nil {
		return nil, err
	} else if fi.Size() > limit {
		return nil, fmt.Errorf("%d bytes are too many", fi.Size())
	}
	return os.ReadFile(path)
}

// appendMedia adds a track to the master playlist: it's off until somebody
// wants it, or their settings do.
func appendMedia(b []byte, t subtitles.Info, name, uri string) []byte {
	b = fmt.Appendf(b, "#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"subs\",NAME=\"%s\"", name)
	if l := quoted(t.Language); l != "" {
		b = fmt.Appendf(b, ",LANGUAGE=\"%s\"", l)
	}
	b = append(b, ",DEFAULT=NO,AUTOSELECT=YES"...)
	if t.Forced {
		b = append(b, ",FORCED=YES"...)
	}
	if c := quoted(t.Characteristics); c != "" {
		b = fmt.Appendf(b, ",CHARACTERISTICS=\"%s\"", c)
	}
	return fmt.Appendf(b, ",URI=\"%s\"\n", uri)
}

// bandwidth is the most bits per second of any segment in the index.
func bandwidth(parts []joined) int64 {
	most := 1.0
	for _, p := range parts {
		for _, s := range segments(p.layout.Fragments) {
			if s.Duration > 0 {
				most = max(most, float64(s.Size*8)/s.Duration.Seconds())
			}
		}
	}
	return int64(math.Ceil(most))
}

var notInLanguage = regexp.MustCompile(`[^a-z0-9-]`)

// fileSuffix is what players know external subtitles by: ".de",
// ".de.forced".
func fileSuffix(t subtitles.Info) string {
	l := strings.ToLower(t.Language)
	if l == "" || len(l) > 35 || notInLanguage.MatchString(l) {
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
