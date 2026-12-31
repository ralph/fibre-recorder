package streams

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/hls"
)

// Media describes a synthetic programme: a test picture and a tone.
type Media struct {
	Video string // an ffmpeg encoder, default libx264; "none": no video
	Audio string // an ffmpeg encoder, default aac; "none": no audio
	Size  string // default 320x180
	// BFrames lets libx264 use B-frames, as broadcasts do: decode and
	// presentation times differ.
	BFrames bool
	// Channels of the audio, default 2.
	Channels int
	// Dolby adds a second audio track in AC-3, a higher tone.
	Dolby  bool
	Length time.Duration
	// Segment is the HLS segment length, default 2 s. Pictures have a
	// keyframe every second.
	Segment time.Duration
	Lead    time.Duration // how much earlier the sound starts
	// Hole leaves the sound out from Hole[0] to Hole[1], keeping its
	// timestamps: the pictures go on.
	Hole [2]time.Duration
	FMP4 bool // HLS segments are fMP4 instead of MPEG-TS
	// Packed makes HLS segments packed audio (bare AAC with ID3 tags), for
	// programmes without video.
	Packed bool
	// LATM puts AAC in MPEG-TS as DVB broadcasts do, which tells its format
	// only every 20 frames.
	LATM bool
	// GOP is the pictures from one keyframe to the next, default 25.
	GOP int
	// Offset is added to all timestamps. MPEG-TS has them in 33 bits: they
	// start over after 95443.7 s.
	Offset time.Duration
}

// TS is the programme as one MPEG-TS stream.
func (m Media) TS(t testing.TB) []byte {
	return ffmpeg(t, append(m.args(), "-f", "mpegts", "pipe:1")...)
}

// HLS is the programme as HLS segments.
func (m Media) HLS(t testing.TB) []Segment {
	t.Helper()
	dir := t.TempDir()
	kind, ext := "mpegts", "ts"
	if m.FMP4 {
		kind, ext = "fmp4", "m4s"
	}
	list := filepath.Join(dir, "index.m3u8")
	ffmpeg(t, append(m.args(), "-f", "hls", "-hls_time", seconds(cmp.Or(m.Segment, 2*time.Second)), "-hls_list_size", "0",
		"-hls_segment_type", kind, "-hls_fmp4_init_filename", "init.mp4",
		"-hls_segment_filename", filepath.Join(dir, "%d."+ext), list)...)
	f, err := os.Open(list)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	p, err := hls.Parse(f, &url.URL{Scheme: "http", Host: Host})
	if err != nil {
		t.Fatal(err)
	}
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	var init []byte
	if m.FMP4 {
		init = read("init.mp4")
	}
	var out []Segment
	for _, s := range p.Media.Segments {
		data := read(s.URI)
		if m.Packed {
			data = Pack(t, data)
		}
		out = append(out, Segment{Data: data, Init: init, Duration: s.Duration})
	}
	return out
}

func (m Media) args() []string {
	video, audio := cmp.Or(m.Video, "libx264"), cmp.Or(m.Audio, "aac")
	var in, out []string
	if video != "none" {
		in = append(in, "-itsoffset", seconds(m.Lead), "-f", "lavfi", "-i", "testsrc2=rate=25:size="+cmp.Or(m.Size, "320x180"))
		out = append(out, "-c:v", video, "-pix_fmt", "yuv420p", "-g", strconv.Itoa(cmp.Or(m.GOP, 25)))
		switch video {
		case "libx264":
			out = append(out, "-preset", "ultrafast", "-sc_threshold", "0")
			if m.BFrames {
				out = append(out, "-bf", "2")
			}
		case "libx265":
			out = append(out, "-preset", "ultrafast", "-tag:v", "hvc1", "-x265-params", "keyint=25:min-keyint=25:scenecut=0:log-level=error")
		}
	}
	if audio != "none" {
		in = append(in, "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000")
		out = append(out, "-c:a", audio, "-ac", strconv.Itoa(cmp.Or(m.Channels, 2)), "-b:a", "128k", "-metadata:s:a:0", "language=deu")
		if m.LATM {
			out = append(out, "-mpegts_flags", "latm")
		}
		if m.Hole[1] > 0 {
			out = append(out, "-af", fmt.Sprintf("aselect=not(between(t\\,%s\\,%s))", seconds(m.Hole[0]), seconds(m.Hole[1])))
		}
	}
	if m.Dolby {
		in = append(in, "-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000")
		n := 0
		for _, a := range in {
			if a == "-i" {
				out = append(out, "-map", strconv.Itoa(n))
				n++
			}
		}
		out = append(out, "-c:a:1", "ac3", "-ac:a:1", "2", "-metadata:s:a:1", "language=eng")
	}
	if m.Offset > 0 {
		out = append(out, "-output_ts_offset", seconds(m.Offset))
	}
	return append(append(in, out...), "-t", seconds(m.Length))
}

func seconds(d time.Duration) string { return strconv.FormatFloat(d.Seconds(), 'f', -1, 64) }

// ffmpeg runs ffmpeg and returns what it writes to pipe:1. Without ffmpeg
// the test is skipped, except in CI.
func ffmpeg(t testing.TB, args ...string) []byte {
	t.Helper()
	return run(t, "ffmpeg", append([]string{"-hide_banner", "-loglevel", "error", "-nostdin"}, args...)...)
}

// Last is the time of the last packet of the streams sel picks ("v", "a").
func Last(t testing.TB, media []byte, sel string) time.Duration {
	t.Helper()
	return slices.Max(times(t, media, sel))
}

// First is the time of the first packet in the file of those streams.
func First(t testing.TB, media []byte, sel string) time.Duration {
	t.Helper()
	return times(t, media, sel)[0]
}

// times are those of the streams' packets, in the order of the file.
func times(t testing.TB, media []byte, sel string) (out []time.Duration) {
	t.Helper()
	for _, f := range strings.Fields(FFprobe(t, media, "-select_streams", sel, "-show_entries", "packet=pts_time", "-of", "csv=p=0")) {
		if v, err := strconv.ParseFloat(strings.Trim(f, ","), 64); err == nil {
			out = append(out, time.Duration(v*float64(time.Second)))
		}
	}
	if len(out) == 0 {
		t.Fatalf("no packets in the streams %q", sel)
	}
	return out
}

// Frames decodes media and returns how many pictures its first video has.
func Frames(t testing.TB, media []byte, args ...string) int {
	t.Helper()
	out := FFprobe(t, media, append(args, "-count_frames", "-select_streams", "v:0", "-show_entries", "stream=nb_read_frames", "-of", "default=nw=1:nk=1")...)
	fields := strings.Fields(out) // twice if there are programmes
	if len(fields) == 0 {
		t.Fatal("no video")
	}
	n, err := strconv.Atoi(fields[0])
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// Tracks lists codec and width or channels of each stream in media.
func Tracks(t testing.TB, media []byte, args ...string) string {
	t.Helper()
	// JSON: ffprobe 8.0 lists a programme's streams again under stream=.
	out := FFprobe(t, media, append(args, "-show_entries", "stream=codec_name,width,channels", "-of", "json")...)
	var answer struct {
		Streams []struct {
			Codec    string `json:"codec_name"`
			Width    int
			Channels int
		}
	}
	if err := json.Unmarshal([]byte(out), &answer); err != nil {
		t.Fatal(err)
	}
	var fields []string
	for _, s := range answer.Streams {
		fields = append(fields, s.Codec)
		for _, n := range []int{s.Width, s.Channels} {
			if n != 0 {
				fields = append(fields, strconv.Itoa(n))
			}
		}
	}
	return strings.Join(fields, " ")
}

// FFprobe runs ffprobe on media and returns its answer.
func FFprobe(t testing.TB, media []byte, args ...string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "media")
	if err := os.WriteFile(file, media, 0o600); err != nil {
		t.Fatal(err)
	}
	return string(run(t, "ffprobe", append(append([]string{"-hide_banner", "-loglevel", "error"}, args...), file)...))
}

// NeedFFmpeg skips the test if ffmpeg or ffprobe is missing, and fails it in
// CI.
func NeedFFmpeg(t testing.TB) {
	t.Helper()
	need(t, "ffmpeg")
	need(t, "ffprobe")
}

func need(t testing.TB, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("%s is missing", name)
		}
		t.Skipf("%s is missing", name)
	}
	return path
}

func run(t testing.TB, name string, args ...string) []byte {
	t.Helper()
	path := need(t, name)
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), path, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatal(fmt.Errorf("%s: %w\n%s", name, err, stderr.Bytes()))
	}
	return stdout.Bytes()
}
