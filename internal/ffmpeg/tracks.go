package ffmpeg

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
)

// Track is a stream that a run records.
type Track struct {
	Stream
	Convert bool // to AAC; otherwise it's copied
}

// Output is what's known about the stream that ffmpeg makes of the track
// before it has.
func (t Track) Output() Stream {
	s := t.Stream
	s.TimeBase, s.Config = "", ""
	if t.Convert {
		s.Codec, s.Profile, s.Level = "aac", "", 0
	}
	return s
}

// Skipped is a stream that a run leaves out.
type Skipped struct {
	Stream
	Why string
}

// Why a stream is left out.
const (
	WhyKind   = "not recorded"    // subtitles, data
	WhySecond = "another video"   // of lower resolution, or a still picture
	WhySilent = "nothing in it"   // announced, but without any media so far
	WhyOther  = "other programme" // of a stream that carries several
)

// Tracks picks what to record (spec §6.2): the video with the highest
// resolution, the first one if several have it, and every audio stream.
// Apple's players handle AAC, AC-3 and E-AC-3, so these are copied and any
// other audio becomes AAC. Video is always copied.
//
// programme are the PIDs of the streams that belong together, nil for all.
// The error wraps ErrNoMedia.
func Tracks(streams []Stream, programme []int) (tracks []Track, skipped []Skipped, err error) {
	unclear := false // video without a size
	var video *Stream
	for i, s := range streams {
		if usableVideo(s) && belongs(s, programme) && (video == nil || s.Width*s.Height > video.Width*video.Height) {
			video = &streams[i]
		}
	}
	if video != nil {
		tracks = append(tracks, Track{Stream: *video})
	}
	for _, s := range streams {
		why := ""
		switch {
		case video != nil && s.Index == video.Index:
			continue
		case !belongs(s, programme):
			why = WhyOther
		case s.Type == "video":
			if why = WhySecond; !s.Cover && !usableVideo(s) {
				why, unclear = WhySilent, true
			}
		case s.Type != "audio":
			why = WhyKind
		case !s.HasFormat():
			why = WhySilent
		}
		if why != "" {
			skipped = append(skipped, Skipped{s, why})
			continue
		}
		tracks = append(tracks, Track{s, !slices.Contains([]string{"aac", "ac3", "eac3"}, s.Codec)})
	}
	if video == nil && unclear { // rather than a recording of the sound alone
		return nil, nil, fmt.Errorf("%w: the video's format isn't clear", ErrNoMedia)
	}
	if len(tracks) == 0 {
		return nil, nil, ErrNoMedia
	}
	return tracks, skipped, nil
}

func usableVideo(s Stream) bool { return s.Type == "video" && s.HasFormat() }

// HasFormat reports whether ffprobe knows the format of an audio or video
// stream: the size of a picture (that isn't a cover), the rate and channels
// of sound.
func (s Stream) HasFormat() bool {
	switch s.Type {
	case "video":
		return !s.Cover && s.Width > 0 && s.Height > 0
	case "audio":
		return s.SampleRate > 0 && s.Channels > 0
	}
	return false
}

func belongs(s Stream, programme []int) bool {
	return programme == nil || slices.Contains(programme, s.ID)
}

// ApplePlays reports whether Apple's players can play a track we recorded.
func ApplePlays(kind, codec string) bool {
	return kind != "video" || codec == "h264" || codec == "hevc"
}

// File names in a run's folder.
const (
	InitFile = "init.mp4"
	listFile = "ffmpeg.m3u8"
	segments = "seg-%05d.m4s"
)

var isSegment = regexp.MustCompile(`^seg-[0-9]{5,}\.m4s$`)

// IsMedia reports whether a file in a run's folder is the init segment or a
// segment, by its name.
func IsMedia(name string) bool { return name == InitFile || isSegment.MatchString(name) }

// args is the command that records tracks from MPEG-TS on stdin to the
// current folder.
func args(tracks []Track) []string {
	a := []string{"-hide_banner", "-loglevel", "warning", "-nostdin", "-nostats", "-y",
		"-protocol_whitelist", "pipe,file", "-f", string(TS), "-i", "pipe:0"}
	for _, t := range tracks {
		// The index may differ between our probe and this process, the PID
		// doesn't.
		a = append(a, "-map", "0:i:"+strconv.Itoa(t.ID))
	}
	a = append(a, "-c", "copy")
	audio := 0
	for _, t := range tracks {
		if t.Type == "video" {
			if t.Codec == "hevc" {
				a = append(a, "-tag:v", "hvc1") // Apple's players don't take hev1
			}
			continue
		}
		n := ":a:" + strconv.Itoa(audio)
		audio++
		switch {
		case t.Convert:
			pairs := (t.Channels + 1) / 2
			a = append(a, "-c"+n, "aac", "-b"+n, strconv.Itoa(128*pairs)+"k")
		case t.Codec == "aac":
			a = append(a, "-bsf"+n, "aac_adtstoasc") // M0
		}
	}
	return append(a, "-f", "hls", "-hls_time", "6", "-hls_list_size", "0",
		// AVPlayer ignores edit lists in HLS, and audio usually starts before
		// the picture. Without them the time is in the fragments.
		"-hls_segment_options", "use_editlist=0",
		"-hls_segment_type", "fmp4", "-hls_flags", "independent_segments+temp_file",
		"-hls_fmp4_init_filename", InitFile, "-hls_segment_filename", segments, listFile)
}
