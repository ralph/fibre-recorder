package recorder

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ralph/fibre-recorder/internal/ffmpeg"
	"github.com/ralph/fibre-recorder/internal/fsutil"
)

// Folders and files of a recording while it's captured.
const (
	runsDir      = "runs"
	manifestFile = "run.json"
	// LiveFile is the playlist over all runs, relative to the recording.
	LiveFile = runsDir + "/live.m3u8"

	// People open the recordings from other machines, so they may be read
	// like any other file there.
	dirMode  = 0o755
	fileMode = 0o644
)

// Manifest is the durable record of a run, runs/NNN/run.json. Segments it
// doesn't list don't exist (spec §6.3).
type Manifest struct {
	Version int `json:"version"`
	// StartedAt is when its media begins, by our clock: when it arrived,
	// less how far behind the live edge it was. Older versions also wrote
	// "dated" when it came from the stream's own clock.
	StartedAt time.Time `json:"started_at"`
	// Gap is how many seconds are missing between the run before and this
	// one, null while the one before is still being finished.
	Gap      *float64  `json:"gap"`
	Tracks   []Track   `json:"tracks"`
	Segments []Segment `json:"segments"`
	// Subtitles are those that came with it. They are no part of its
	// format.
	Subtitles []SubtitleTrack `json:"subtitles,omitempty"`
}

// Track is a recorded track.
type Track struct {
	Format
	Profile   string `json:"profile,omitempty"` // of the source
	Level     int    `json:"level,omitempty"`
	Language  string `json:"language,omitempty"`
	Converted bool   `json:"converted,omitempty"`
}

// Format is the format of a track, as the run's init section has it.
type Format struct {
	Type       string `json:"type"`
	Codec      string `json:"codec"`
	Width      int    `json:"width,omitempty"`
	Height     int    `json:"height,omitempty"`
	SampleRate int    `json:"sample_rate,omitempty"`
	Channels   int    `json:"channels,omitempty"`
	Layout     string `json:"channel_layout,omitempty"`
	TimeBase   string `json:"time_base"`
	Config     string `json:"config,omitempty"` // a hash of the decoder configuration
}

// Segment is a piece of a run.
type Segment struct {
	Name     string  `json:"name"`
	Duration float64 `json:"duration"` // in seconds
	Bytes    int64   `json:"bytes"`
}

// Length is how long the segment is.
func (s Segment) Length() time.Duration { return seconds(s.Duration) }

// SameFormat reports whether two runs can be joined into one file: the same
// tracks, set up the same way (spec §6.4), with the languages in the same
// order.
func SameFormat(a, b []Track) bool {
	return slices.EqualFunc(a, b, func(a, b Track) bool { return a.Format == b.Format && a.Language == b.Language })
}

// Duration is how much media the run has.
func (m *Manifest) Duration() time.Duration {
	s := 0.0
	for _, seg := range m.Segments {
		s += seg.Duration
	}
	return seconds(s)
}

// Bytes is how much space the run's segments take.
func (m *Manifest) Bytes() (n int64) {
	for _, s := range m.Segments {
		n += s.Bytes
	}
	return n
}

func (m *Manifest) end() time.Time { return m.StartedAt.Add(m.Duration()) }

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// Run is a captured run on the disk.
type Run struct {
	Number int
	Dir    string // has ffmpeg.InitFile and the segments
	Manifest
}

func runName(n int) string { return fmt.Sprintf("%03d", n) }

var isRunName = regexp.MustCompile(`^[0-9]{3,}$`)

// RunFile returns where a media file is that the live playlist lists, below
// the recording's folder. It's false for anything that is none by its name.
func RunFile(uri string) (string, bool) {
	run, file, _ := strings.Cut(uri, "/")
	return path.Join(runsDir, run, file), isRunName.MatchString(run) && ffmpeg.IsMedia(file)
}

// LiveState reads from a live playlist whether it lists media, and whether
// the recording has ended.
func LiveState(playlist []byte) (media, ended bool) {
	return bytes.Contains(playlist, []byte("#EXTINF")), bytes.Contains(playlist, []byte("#EXT-X-ENDLIST"))
}

// LoadRuns reads the runs in a recording's folder, in order. It changes
// nothing, so it's safe while the recording is captured.
func LoadRuns(dir string) ([]Run, error) {
	runs, _, err := scan(dir)
	return runs, err
}

// scan returns the runs that have a manifest, and the folders of those that
// don't.
func scan(dir string) (runs []Run, others []string, err error) {
	entries, err := os.ReadDir(filepath.Join(dir, runsDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}
	for _, e := range entries {
		n, err := strconv.Atoi(e.Name())
		if err != nil || !e.IsDir() || n <= 0 {
			continue
		}
		run := Run{Number: n, Dir: filepath.Join(dir, runsDir, e.Name())}
		b, err := os.ReadFile(filepath.Join(run.Dir, manifestFile))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, nil, err
		}
		if err != nil || json.Unmarshal(b, &run.Manifest) != nil {
			others = append(others, run.Dir)
			continue
		}
		runs = append(runs, run)
	}
	slices.SortFunc(runs, func(a, b Run) int { return a.Number - b.Number })
	return runs, others, nil
}

// Reconcile is LoadRuns after a crash: whatever no manifest lists is
// deleted, and whatever isn't on the disk is taken off the manifests (spec
// §6.6). Don't call it while the recording is captured.
func Reconcile(dir string) ([]Run, error) {
	found, others, err := scan(dir)
	if err != nil {
		return nil, err
	}
	var runs []Run
	for _, run := range found {
		segments, err := present(run.Dir, run.Segments)
		if err != nil {
			return nil, err
		}
		if len(segments) == 0 {
			others = append(others, run.Dir)
			continue
		}
		if len(segments) < len(run.Segments) {
			run.Segments = segments
			if err := run.save(); err != nil {
				return nil, err
			}
		}
		if err := tidy(run.Dir, segments); err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	for _, dir := range others {
		if err := os.RemoveAll(dir); err != nil {
			return nil, err
		}
	}
	return runs, nil
}

// present returns the segments up to the first one that isn't there in full:
// after a power cut the manifest may know more than the disk does.
func present(dir string, segments []Segment) ([]Segment, error) {
	if fi, err := os.Stat(filepath.Join(dir, ffmpeg.InitFile)); errors.Is(err, fs.ErrNotExist) || err == nil && fi.Size() == 0 {
		return nil, nil
	}
	for i, s := range segments {
		fi, err := os.Stat(filepath.Join(dir, filepath.Base(s.Name)))
		if errors.Is(err, fs.ErrNotExist) || err == nil && fi.Size() != s.Bytes {
			return segments[:i], nil
		}
		if err != nil {
			return nil, err
		}
	}
	return segments, nil
}

// tidy deletes what isn't part of a finished run. Subtitles are let be: a
// crash may have come between their file and the manifest.
func tidy(dir string, segments []Segment) error {
	keep := map[string]bool{manifestFile: true, ffmpeg.InitFile: true}
	for _, s := range segments {
		keep[s.Name] = true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !keep[e.Name()] && !isSubtitleFile.MatchString(e.Name()) {
			err = errors.Join(err, os.Remove(filepath.Join(dir, e.Name())))
		}
	}
	return err
}

func (r *Run) save() error {
	b, err := json.Marshal(r.Manifest)
	if err != nil {
		return err
	}
	return fsutil.ReplaceDurably(filepath.Join(r.Dir, manifestFile), b, fileMode)
}

// minTarget is the playlist's target duration. It mustn't change while a
// player follows the playlist, so it leaves room for keyframes that are
// further apart than usual.
const minTarget = 8

// livePlaylist is an EVENT playlist over runs (spec §6.3). Players start at
// its beginning: without EXT-X-START, AVPlayer begins with what is on now.
func livePlaylist(runs []Run, ended bool) []byte {
	target, segments := minTarget, 0
	for _, r := range runs {
		segments += len(r.Segments)
		for _, s := range r.Segments {
			target = max(target, int(s.Duration+0.5))
		}
	}
	// It's written again with every new segment, and has thousands of them
	// after a few hours: those are appended without fmt.
	b := make([]byte, 0, 512+64*segments)
	b = fmt.Appendf(b, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:EVENT\n#EXT-X-INDEPENDENT-SEGMENTS\n#EXT-X-START:TIME-OFFSET=0,PRECISE=YES\n", target)
	for i, r := range runs {
		if i > 0 {
			b = append(b, "#EXT-X-DISCONTINUITY\n"...)
		}
		name := runName(r.Number)
		b = fmt.Appendf(b, "#EXT-X-MAP:URI=\"%s/%s\"\n#EXT-X-PROGRAM-DATE-TIME:%s\n", name, ffmpeg.InitFile, r.StartedAt.UTC().Format("2006-01-02T15:04:05.000Z"))
		for _, s := range r.Segments {
			b = append(b, "#EXTINF:"...)
			b = strconv.AppendFloat(b, s.Duration, 'f', 6, 64)
			b = append(b, ",\n"...)
			b = append(b, name...)
			b = append(b, '/')
			b = append(b, s.Name...)
			b = append(b, '\n')
		}
	}
	if ended {
		b = append(b, "#EXT-X-ENDLIST\n"...)
	}
	return b
}

// RemoveRuns deletes all captured runs and the live playlist.
func RemoveRuns(dir string) error { return os.RemoveAll(filepath.Join(dir, runsDir)) }
