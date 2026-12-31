package finalize

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/recorder"
	"github.com/ralph/fibre-recorder/internal/subtitles"
	"github.com/ralph/fibre-recorder/internal/testutil/streams"
)

func cue(from, to float64, text string) subtitles.Cue {
	sec := func(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }
	return subtitles.Cue{Start: sec(from), End: sec(to), Text: text}
}

// subtitle adds tracks to a run, as the recorder does. One without cues has
// no file.
func subtitle(t *testing.T, dir string, number int, tracks map[subtitles.Info][]subtitles.Cue, order ...subtitles.Info) {
	t.Helper()
	path := filepath.Join(dir, "runs", fmt.Sprintf("%03d", number), "run.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m recorder.Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for i, info := range order {
		s := recorder.SubtitleTrack{Info: info, File: fmt.Sprintf("subtitles-%d.vtt", i+1)}
		m.Subtitles = append(m.Subtitles, s)
		if len(tracks[info]) == 0 {
			continue
		}
		text := subtitles.Header("STYLE\n::cue { color: red }\n\n")
		for _, c := range tracks[info] {
			text = subtitles.AppendCue(text, c)
		}
		if err := os.WriteFile(filepath.Join(filepath.Dir(path), s.File), text, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if b, err = json.Marshal(m); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func readCues(t *testing.T, path string) (out string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := subtitles.Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range f.Cues {
		out += fmt.Sprintf("%s %.1f-%.1f, ", c.Text, c.Start.Seconds(), c.End.Seconds())
	}
	return out
}

func TestSubtitles(t *testing.T) {
	t.Parallel()
	small, large := streams.Media{Length: 8 * time.Second}, streams.Media{Length: 8 * time.Second, Size: "640x360"}
	dir := record(t, small, small, large)
	german := subtitles.Info{Name: "Deutsch", Language: "de"}
	loud := subtitles.Info{Name: "Deutsch", Language: "de", Characteristics: "public.accessibility.describes-music-and-sound"}
	english := subtitles.Info{Name: "Eng\"lish\n", Language: "en", Forced: true}
	never := subtitles.Info{Name: "Never", Language: "fr"}
	subtitle(t, dir, 1, map[subtitles.Info][]subtitles.Cue{
		// Sent out of order, cut in two, sent twice, and longer than the run.
		german: {cue(4, 5, "b"), cue(1, 2, "a"), cue(2, 3, "a"), cue(4, 5, "b"), cue(7, 99, "c")},
		loud:   {cue(1, 2, "loud")},
	}, german, loud, never)
	subtitle(t, dir, 2, map[subtitles.Info][]subtitles.Cue{german: {cue(3, 4, "d")}}, german)
	subtitle(t, dir, 3, map[subtitles.Info][]subtitles.Cue{english: {cue(1, 2, "e")}}, english)
	info := finalize(t, finalizer(t, tools(t)), dir)

	if got := files(t, dir); got != "index.m3u8 master.m3u8 part1.de.2.vtt part1.de.vtt part1.en.forced.vtt part1.mp4 part2.de.2.vtt part2.de.vtt part2.en.forced.vtt part2.mp4 "+
		"recording.json runs subtitles.de.2.m3u8 subtitles.de.m3u8 subtitles.en.forced.m3u8 thumbnail.jpg" {
		t.Errorf("files: %s", got)
	}
	for name, want := range map[string]string{
		"part1.de.vtt": "a 1.0-3.0, b 4.0-5.0, c 7.0-8.0, d 11.0-12.0, ", "part2.de.vtt": "",
		"part1.de.2.vtt": "loud 1.0-2.0, ", "part1.en.forced.vtt": "", "part2.en.forced.vtt": "e 1.0-2.0, ",
	} {
		if got := readCues(t, filepath.Join(dir, name)); got != want {
			t.Errorf("%s: %s", name, got)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "part1.de.vtt")); !strings.Contains(string(b), "::cue { color: red }") {
		t.Errorf("no style in\n%s", b)
	}
	b, _ := os.ReadFile(filepath.Join(dir, MasterFile))
	before, after, _ := strings.Cut(string(b), "BANDWIDTH=")
	rate, after, _ := strings.Cut(after, ",")
	if want := `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="Deutsch",LANGUAGE="de",DEFAULT=NO,AUTOSELECT=YES,URI="subtitles.de.m3u8"
#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="Deutsch 2",LANGUAGE="de",DEFAULT=NO,AUTOSELECT=YES,CHARACTERISTICS="public.accessibility.describes-music-and-sound",URI="subtitles.de.2.m3u8"
#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="English",LANGUAGE="en",DEFAULT=NO,AUTOSELECT=YES,FORCED=YES,URI="subtitles.en.forced.m3u8"
#EXT-X-STREAM-INF:SUBTITLES="subs"
index.m3u8
`; before+after != want || len(rate) < 6 {
		t.Errorf("%s", b)
	}
	b, _ = os.ReadFile(filepath.Join(dir, "subtitles.de.m3u8"))
	if want := fmt.Sprintf("#EXTINF:%.6f,\npart1.de.vtt\n#EXT-X-DISCONTINUITY\n#EXTINF:%.6f,\npart2.de.vtt\n#EXT-X-ENDLIST\n", info.Parts[0].Seconds, info.Parts[1].Seconds); !strings.HasSuffix(string(b), want) {
		t.Errorf("%s", b)
	}
	if s := info.Parts[1].Subtitles; len(s) != 3 || s[0] != (Subtitles{german, "part2.de.vtt"}) {
		t.Errorf("%+v", s)
	}
	for _, p := range info.Parts {
		for _, s := range p.Subtitles {
			if !IsSubtitles(s.File) {
				t.Errorf("%s isn't served", s.File)
			}
		}
	}
}

// A recording is finished without its subtitles if they can't be written.
func TestSubtitlesFail(t *testing.T) {
	t.Parallel()
	bench(t, func(t *testing.T, dir string, f *Finalizer, _ *fakeTools) {
		german := subtitles.Info{Language: "de"}
		subtitle(t, dir, 1, map[subtitles.Info][]subtitles.Cue{german: {cue(1, 2, "a")}}, german, subtitles.Info{Language: "en"})
		// The second track can't be read, after the first one could.
		if err := os.Mkdir(filepath.Join(dir, "runs", "001", "subtitles-2.vtt"), 0o755); err != nil {
			t.Fatal(err)
		}
		if info, err := f.Run(t.Context(), job(dir)); err != nil || info.Parts[0].Subtitles != nil {
			t.Errorf("%+v, %v", info, err)
		}
		if got := files(t, dir); got != "index.m3u8 recording.json recording.mp4 runs" {
			t.Errorf("files: %s", got)
		}
	})
}

func TestIsSubtitles(t *testing.T) {
	for _, name := range []string{"", "recording.vtt", "x.de.vtt", "recording.de.vtt/x", "recording.../x.vtt", "recording.json", "subtitles.m3u8", IndexFile} {
		if IsSubtitles(name) {
			t.Errorf("%q is served", name)
		}
	}
	for want, in := range map[string]subtitles.Info{".de-at": {Language: "de-AT"}, ".und": {}, ".und.forced": {Language: "../x", Forced: true}} {
		if got := fileSuffix(in); got != want || !IsSubtitles("part12"+got+".vtt") {
			t.Errorf("%+v: %s", in, got)
		}
	}
	if !slices.Equal(tidyCues([]subtitles.Cue{cue(1, 2, "a"), cue(1.5, 3, "b"), cue(2, 4, "a"), cue(5, 6, "a")}), []subtitles.Cue{cue(1, 4, "a"), cue(1.5, 3, "b"), cue(5, 6, "a")}) {
		t.Error("cues that belong together aren't joined")
	}
}
