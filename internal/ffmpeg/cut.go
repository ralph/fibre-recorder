package ffmpeg

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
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
// one. It has one input.
type Cutter interface {
	Pipe
	// Pieces are the pieces finished since the last call: ffmpeg lists a
	// piece once it's complete. Not safe for concurrent use.
	Pieces() ([]Piece, error)
	// Grew reports whether a stream has turned up that wasn't there when
	// ffmpeg started: it leaves that out, so cutting has to start again to
	// have it.
	Grew() bool
}

type cutter struct {
	*process
	grew newStreams
	read int64 // of the list
}

// CutStreams says what Cut cuts.
type CutStreams struct {
	// IDs are the PIDs of the streams to cut. ffmpeg needs to know the
	// format of each.
	IDs []int
	// Known are the PIDs of every stream ffprobe found, cut or not: any
	// other audio or video that ffmpeg finds is a stream that turned up.
	Known []int
	// Video means the first stream is video.
	Video bool
	// Probed is how many bytes from the start of the stream ffprobe found
	// those formats in (0: unknown). ffmpeg looks at no more before it
	// starts, where it can: further on, the stream may already have
	// changed.
	Probed int
}

// Cut starts cutting streams into pieces in dir, which must exist. The
// pieces' timestamps start at zero; ffmpeg closes a jump in the stream's of
// more than ten seconds (its default), and keeps a shorter one, such as one
// track's gap, as it is. Their streams get PIDs of ffmpeg's. Without video,
// every audio frame would be a keyframe: then a piece is about a second.
func (t *Tools) Cut(dir string, s CutStreams) (Cutter, error) {
	every := "0.01" // every keyframe
	if !s.Video {
		every = "1"
	}
	var maps []string
	for _, id := range s.IDs {
		maps = append(maps, "-map", "0:i:"+strconv.Itoa(id))
	}
	args := []string{
		// The streams ffmpeg found are information, a new one later a
		// warning.
		"-hide_banner", "-loglevel", "info", "-nostdin", "-nostats", "-y",
		"-protocol_whitelist", "pipe,file",
	}
	if s.Probed > 0 {
		args = append(args, "-probesize", strconv.Itoa(max(s.Probed, 32)))
	}
	args = append(args, "-f", string(TS), "-i", "pipe:0")
	args = append(append(args, maps...), "-c", "copy",
		"-f", "segment", "-segment_format", string(TS), "-segment_time", every,
		"-segment_list", pieceList, "-segment_list_type", "csv",
		"piece-%06d.ts")
	c := &cutter{grew: newStreams{known: map[int]bool{}}}
	for _, id := range s.Known {
		c.grew.known[id] = true
	}
	p, err := t.start(dir, 1, args, func(keep io.Writer) io.Writer {
		c.grew.keep = keep
		return &c.grew
	})
	if err != nil {
		return nil, err
	}
	c.process = p
	return c, nil
}

func (c *cutter) Grew() bool { return c.grew.seen.Load() }

// newStreams watches ffmpeg's log for audio or video it didn't know of: in
// the streams it found at the start ("Stream #0:2[0x102]: Audio: ac3 …"),
// or one that turns up later ("New audio stream with index 2 at pos:609872
// and DTS:13.39s"). It keeps the rest, but for a line per piece.
type newStreams struct {
	known map[int]bool
	keep  io.Writer
	line  []byte
	seen  atomic.Bool
}

// found matches a stream in ffmpeg's description of its input. Its
// description of the output has no PIDs.
var found = regexp.MustCompile(`Stream #0:\d+\[0x([0-9a-f]+)\](\([^)]*\))?: (Audio|Video):`)

func (n *newStreams) Write(b []byte) (int, error) {
	for _, c := range b {
		if c != '\n' {
			if len(n.line) < 512 {
				n.line = append(n.line, c)
			}
			continue
		}
		l := string(n.line)
		n.line = n.line[:0]
		if strings.Contains(l, "New audio stream") || strings.Contains(l, "New video stream") {
			n.seen.Store(true)
		}
		if m := found.FindStringSubmatch(l); m != nil {
			if id, err := strconv.ParseInt(m[1], 16, 32); err == nil && !n.known[int(id)] {
				n.seen.Store(true)
			}
		}
		if !strings.Contains(l, "Opening '") {
			n.keep.Write([]byte(l + "\n"))
		}
	}
	return len(b), nil
}

func (c *cutter) Pieces() ([]Piece, error) {
	f, err := os.Open(filepath.Join(c.dir, pieceList))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil // none yet
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.NewSectionReader(f, c.read, 1<<30))
	if err != nil {
		return nil, err
	}
	// ffmpeg appends: a line without its end is still being written.
	var pieces []Piece
	for line := range strings.Lines(string(b[:bytes.LastIndexByte(b, '\n')+1])) {
		p, err := parsePiece(strings.TrimSpace(line))
		if err != nil {
			return pieces, err
		}
		pieces = append(pieces, p)
		c.read += int64(len(line))
	}
	return pieces, nil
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
