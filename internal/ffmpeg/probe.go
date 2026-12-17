package ffmpeg

import (
	"bytes"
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
	// Programmes are the numbers of the MPEG-TS programmes it belongs to:
	// programmes may share a stream.
	Programmes []int
	// Packets is how many packets of it there are in what was probed.
	Packets int
}

// probeTime bounds a probe (spec §6.2).
const probeTime = 10 * time.Second

// Probe describes the streams in the start of some media, which may come in
// parts. The error wraps ErrNoMedia if ffprobe can't make sense of it.
func (t *Tools) Probe(format Format, parts ...[]byte) ([]Stream, error) {
	return t.probe(context.Background(), format, parts...)
}

func (t *Tools) probe(ctx context.Context, format Format, parts ...[]byte) ([]Stream, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTime)
	defer cancel()
	readers := make([]io.Reader, len(parts))
	for i, p := range parts {
		readers[i] = bytes.NewReader(p)
	}
	out, err := t.run(ctx, t.ffprobe, "", io.MultiReader(readers...), "-hide_banner", "-loglevel", "error",
		"-protocol_whitelist", "pipe", "-f", string(format),
		"-show_data_hash", "sha256", "-count_packets", "-show_entries", "program=program_id:program_stream=index", "-show_streams", "-of", "json", "-i", "pipe:0")
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && exit.Exited() {
		return nil, fmt.Errorf("%w: %w", ErrNoMedia, err)
	}
	if err != nil {
		return nil, err
	}
	return parseProbe(out)
}

func parseProbe(b []byte) ([]Stream, error) {
	var answer struct {
		Programs []struct {
			ID      int `json:"program_id"`
			Streams []struct{ Index int }
		}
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
			Packets       string `json:"nb_read_packets"`
			Disposition   struct {
				AttachedPic int `json:"attached_pic"`
			}
			Tags struct{ Language string }
		}
	}
	if err := json.Unmarshal(b, &answer); err != nil {
		return nil, fmt.Errorf("ffprobe's answer: %w", err)
	}
	programmes := map[int][]int{} // by stream index
	for _, p := range answer.Programs {
		for _, s := range p.Streams {
			programmes[s.Index] = append(programmes[s.Index], p.ID)
		}
	}
	var out []Stream
	for _, s := range answer.Streams {
		id, _ := strconv.ParseInt(s.ID, 0, 32)
		rate, _ := strconv.Atoi(s.SampleRate)
		packets, _ := strconv.Atoi(s.Packets)
		if s.Tags.Language == "und" {
			s.Tags.Language = ""
		}
		out = append(out, Stream{
			Index: s.Index, ID: int(id), Type: s.CodecType, Codec: s.CodecName, Cover: s.Disposition.AttachedPic != 0,
			Profile: s.Profile, Level: s.Level, Width: s.Width, Height: s.Height,
			SampleRate: rate, Channels: s.Channels, Layout: s.Layout, TimeBase: s.TimeBase,
			Config: s.Hash, Language: s.Tags.Language,
			Programmes: programmes[s.Index], Packets: packets,
		})
	}
	return out, nil
}
