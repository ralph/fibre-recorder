package ffmpeg

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
)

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

// Probe describes the streams in data, the start of some media.
func (t *Tools) Probe(ctx context.Context, format Format, data []byte) ([]Stream, error) {
	var stdout bytes.Buffer
	var stderr tail
	cmd := exec.CommandContext(ctx, t.ffprobe, "-hide_banner", "-loglevel", "error",
		"-protocol_whitelist", "pipe", "-f", string(format),
		"-show_data_hash", "sha256", "-show_streams", "-of", "json", "-i", "pipe:0")
	cmd.Env = t.env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(data), &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("ffprobe: %w: %s", err, &stderr)
	}
	return parseProbe(stdout.Bytes())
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
