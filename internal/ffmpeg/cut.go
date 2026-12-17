package ffmpeg

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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
// one. Write, Finish, Done and Err are those of a Process.
type Cutter struct {
	*process
	size   int64 // of the list, as far as read
	pieces []Piece
}

// Cut starts cutting the programme with that number (0: the whole stream)
// into pieces in dir, which must exist. The pieces' timestamps start at
// zero and run on across a jump in the stream's (ffmpeg closes any of more
// than a second); the programme's streams get PIDs of ffmpeg's. Without
// video, every audio frame would be a keyframe: then a piece is about a
// second.
func (t *Tools) Cut(dir string, programme int, video bool) (*Cutter, error) {
	every := "0.01" // every keyframe
	if !video {
		every = "1"
	}
	streams := "0"
	if programme > 0 {
		streams = "0:p:" + strconv.Itoa(programme)
	}
	p, err := t.start(dir, 1, []string{
		"-hide_banner", "-loglevel", "warning", "-nostdin", "-nostats", "-y",
		"-dts_delta_threshold", "1", "-protocol_whitelist", "pipe,file", "-f", string(TS), "-i", "pipe:0",
		"-map", streams, "-c", "copy",
		"-f", "segment", "-segment_format", string(TS), "-segment_time", every,
		"-segment_list", pieceList, "-segment_list_type", "csv",
		"piece-%06d.ts",
	})
	if err != nil {
		return nil, err
	}
	return &Cutter{process: p}, nil
}

// Pieces are the pieces finished so far. They're only ever added to: ffmpeg
// lists a piece once it's complete. Not safe for concurrent use.
func (c *Cutter) Pieces() ([]Piece, error) {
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
