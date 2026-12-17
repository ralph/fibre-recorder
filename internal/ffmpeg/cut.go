package ffmpeg

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// pieceList is the list of finished pieces a Cutter keeps, one line each:
// name, start and end in seconds of the stream's time.
const pieceList = "pieces.csv"

// Piece is a stretch of a stream that starts at a keyframe, in MPEG-TS.
type Piece struct {
	Name       string // in the Cutter's folder
	Start, End time.Duration
}

// Cutter is the first of two ffmpeg stages (decision 42h): it cuts an
// MPEG-TS stream, without touching the media, into pieces that each start
// at a keyframe, so that a format change can only come at the start of
// one. Write, Finish, Done and Err are those of a Process; Write takes
// input 0 only.
type Cutter interface {
	Write(input int, data []byte) error
	Finish()
	Done() <-chan struct{}
	Err() error
	// Pieces are the pieces finished so far. They're only ever added to:
	// ffmpeg lists a piece once it's complete. Not safe for concurrent use.
	Pieces() ([]Piece, error)
	// Grew reports whether a stream has turned up that wasn't there when
	// ffmpeg started: it leaves that out, so cutting has to start again to
	// have it.
	Grew() bool
}

type cutter struct {
	*process
	grew   newStreams
	size   int64 // of the list, as far as read
	pieces []Piece
}

// Cut starts cutting the streams with these IDs (PIDs) into pieces in dir,
// which must exist. ffmpeg needs to know the format of each: others are
// left out. probed is how many bytes from the start of the stream ffprobe
// found those formats in (0: unknown). ffmpeg looks at no more before it
// starts: further on, the stream may already have changed. The pieces' timestamps start at zero and run on across a jump
// in the stream's (ffmpeg closes any of more than a second); their streams
// get PIDs of ffmpeg's. Without video, every audio frame would be a
// keyframe: then a piece is about a second.
func (t *Tools) Cut(dir string, ids []int, video bool, probed int) (Cutter, error) {
	every := "0.01" // every keyframe
	if !video {
		every = "1"
	}
	var maps []string
	for _, id := range ids {
		maps = append(maps, "-map", "0:i:"+strconv.Itoa(id))
	}
	args := []string{
		// info: that's where ffmpeg tells of a new stream.
		"-hide_banner", "-loglevel", "info", "-nostdin", "-nostats", "-y",
		"-dts_delta_threshold", "1", "-protocol_whitelist", "pipe,file",
	}
	if probed > 0 {
		args = append(args, "-probesize", strconv.Itoa(max(probed, 32)))
	}
	args = append(args, "-f", string(TS), "-i", "pipe:0")
	args = append(append(args, maps...), "-c", "copy",
		"-f", "segment", "-segment_format", string(TS), "-segment_time", every,
		"-segment_list", pieceList, "-segment_list_type", "csv",
		"piece-%06d.ts")
	c := &cutter{}
	p, err := t.start(dir, 1, args, &c.grew)
	if err != nil {
		return nil, err
	}
	c.process = p
	return c, nil
}

func (c *cutter) Grew() bool { return c.grew.seen.Load() }

// newStreams watches ffmpeg's log for "New audio stream with index 2 at
// pos:609872 and DTS:13.39s" (or video). Subtitles and data don't count.
type newStreams struct {
	line []byte
	seen atomic.Bool
}

func (n *newStreams) Write(b []byte) (int, error) {
	for _, c := range b {
		if c != '\n' {
			if len(n.line) < 512 {
				n.line = append(n.line, c)
			}
			continue
		}
		if l := string(n.line); strings.Contains(l, "New audio stream") || strings.Contains(l, "New video stream") {
			n.seen.Store(true)
		}
		n.line = n.line[:0]
	}
	return len(b), nil
}

func (c *cutter) Pieces() ([]Piece, error) {
	b, err := os.ReadFile(filepath.Join(c.dir, pieceList))
	if errors.Is(err, os.ErrNotExist) {
		return c.pieces, nil // none yet
	}
	if err != nil || int64(len(b)) == c.size {
		return c.pieces, err
	}
	// ffmpeg appends: a line without its end is still being written.
	done := b[:bytes.LastIndexByte(b, '\n')+1]
	for line := range strings.Lines(string(done[c.size:])) {
		p, err := parsePiece(strings.TrimSpace(line))
		if err != nil {
			return c.pieces, err
		}
		c.pieces = append(c.pieces, p)
	}
	c.size = int64(len(done))
	return c.pieces, nil
}

func parsePiece(line string) (Piece, error) {
	fields := strings.Split(line, ",")
	if len(fields) != 3 || filepath.Base(fields[0]) != fields[0] {
		return Piece{}, fmt.Errorf("ffmpeg's list of pieces: %q", line)
	}
	var times [2]time.Duration
	for i, f := range fields[1:] {
		s, err := strconv.ParseFloat(f, 64)
		if err != nil {
			return Piece{}, fmt.Errorf("ffmpeg's list of pieces: %q", line)
		}
		times[i] = time.Duration(s * float64(time.Second))
	}
	return Piece{Name: fields[0], Start: times[0], End: times[1]}, nil
}
