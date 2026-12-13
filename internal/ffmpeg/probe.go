package ffmpeg

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"time"
)

// ErrNoMedia is input with nothing in it that can be recorded.
var ErrNoMedia = errors.New("there is nothing in the stream that can be recorded")

// Format is how media is packed, by ffmpeg's name.
type Format string

const (
	TS  Format = "mpegts"
	MP4 Format = "mp4"
)

// Stream is one stream of a piece of media.
type Stream struct {
	Index int
	ID    int    // the PID in MPEG-TS, the track in MP4
	Type  string // video, audio, subtitle, data
	Codec string
	// Cover is a still picture that counts as video.
	Cover      bool
	Profile    string
	Level      int
	Width      int
	Height     int
	SampleRate int
	Channels   int
	Layout     string
	TimeBase   string
	// Config is a hash of what the decoder is set up with (SPS and PPS,
	// AudioSpecificConfig), "" without one.
	Config   string
	Language string
}

// probeTime bounds a probe (spec §6.2).
const probeTime = 10 * time.Second

// Probe describes the streams in the start of some media, which may come in
// parts. The error wraps ErrNoMedia if ffprobe can't make sense of it.
func (t *Tools) Probe(format Format, parts ...[]byte) ([]Stream, error) {
	ctx, cancel := context.WithTimeout(context.Background(), probeTime)
	defer cancel()
	readers := make([]io.Reader, len(parts))
	for i, p := range parts {
		readers[i] = bytes.NewReader(p)
	}
	var stderr tail
	cmd := exec.CommandContext(ctx, t.ffprobe, "-hide_banner", "-loglevel", "error",
		"-protocol_whitelist", "pipe", "-f", string(format),
		"-show_data_hash", "sha256", "-show_streams", "-of", "json", "-i", "pipe:0")
	cmd.Env = t.env
	cmd.Stdin, cmd.Stderr = io.MultiReader(readers...), &stderr
	out, err := cmd.Output()
	if err != nil {
		if exit := (*exec.ExitError)(nil); ctx.Err() == nil && errors.As(err, &exit) && exit.Exited() {
			return nil, fmt.Errorf("%w: ffprobe: %s", ErrNoMedia, &stderr)
		}
		return nil, fmt.Errorf("ffprobe: %w", cmp.Or(ctx.Err(), err))
	}
	return parseProbe(out)
}

func parseProbe(b []byte) ([]Stream, error) {
	var answer struct {
		Streams []struct {
			Index         int
			ID            string
			CodecType     string `json:"codec_type"`
			CodecName     string `json:"codec_name"`
			Profile       string
			Level         int
			Width, Height int
			SampleRate    string `json:"sample_rate"`
			Channels      int
			Layout        string `json:"channel_layout"`
			TimeBase      string `json:"time_base"`
			Hash          string `json:"extradata_hash"`
			Disposition   struct {
				AttachedPic int `json:"attached_pic"`
			}
			Tags struct{ Language string }
		}
	}
	if err := json.Unmarshal(b, &answer); err != nil {
		return nil, fmt.Errorf("ffprobe's answer: %w", err)
	}
	var out []Stream
	for _, s := range answer.Streams {
		id, _ := strconv.ParseInt(s.ID, 0, 32)
		rate, _ := strconv.Atoi(s.SampleRate)
		if s.Tags.Language == "und" {
			s.Tags.Language = ""
		}
		out = append(out, Stream{
			Index: s.Index, ID: int(id), Type: s.CodecType, Codec: s.CodecName, Cover: s.Disposition.AttachedPic != 0,
			Profile: s.Profile, Level: s.Level, Width: s.Width, Height: s.Height,
			SampleRate: rate, Channels: s.Channels, Layout: s.Layout, TimeBase: s.TimeBase,
			Config: s.Hash, Language: s.Tags.Language,
		})
	}
	return out, nil
}
