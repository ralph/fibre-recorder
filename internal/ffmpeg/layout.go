package ffmpeg

import (
	"bufio"
	"bytes"
	"container/heap"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Layout is how the media of a fragmented MP4 file lies in it, as ffprobe
// tells it: what finalize checks, and what its byte-range index needs.
type Layout struct {
	// Init is the size of the init section (ftyp and moov), which is at the
	// start of the file. Measure leaves it 0.
	Init      int64
	Fragments []Fragment
	Samples   int64         // pictures and audio frames
	End       time.Duration // of the last one, in decode time
	Streams   []Stream      // as the init section tells them
}

// Fragment is a piece of a file that can be decoded on its own, given the
// init section.
type Fragment struct {
	Offset, Size    int64
	Start, Duration time.Duration // of the video, or the first track without one; the last one goes on to the end
}

// Duration is how long the file is.
func (l Layout) Duration() time.Duration { return l.End - l.Fragments[0].Start }

// Layout reads a file made by Join. Go reads only the sizes of its first two
// boxes, where the init section ends: ffprobe doesn't tell.
func (t *Tools) Layout(ctx context.Context, path string) (Layout, error) {
	f, err := os.Open(path)
	if err != nil {
		return Layout{}, err
	}
	defer f.Close()
	size, err := initSize(f)
	if err != nil {
		return Layout{}, err
	}
	init := make([]byte, size)
	if _, err := f.ReadAt(init, 0); err != nil {
		return Layout{}, err
	}
	streams, err := t.Probe(MP4, init)
	if err != nil {
		return Layout{}, err
	}
	l, err := t.layout(ctx, "file:"+path, nil, size, streams)
	l.Streams = streams
	if err == nil && len(l.Fragments) == 0 {
		err = errors.New("there are no fragments in the file")
	}
	return l, err
}

// Measure counts the samples of a run, given its init section and its
// segments in order, and tells when the last one ends.
func (t *Tools) Measure(ctx context.Context, init []byte, segments []string) (Layout, error) {
	streams, err := t.Probe(MP4, init)
	if err != nil {
		return Layout{}, err
	}
	in := &files{names: segments}
	defer in.Close()
	l, err := t.layout(ctx, "pipe:0", io.MultiReader(bytes.NewReader(init), in), 0, streams)
	if err == nil && l.Samples == 0 {
		err = errors.New("there is no media in it")
	}
	return l, err
}

// initSize reads where the ftyp and moov boxes at the start of a file end.
func initSize(r io.ReaderAt) (int64, error) {
	var at int64
	for _, want := range []string{"ftyp", "moov"} {
		var h [8]byte
		if _, err := r.ReadAt(h[:], at); err != nil {
			return 0, fmt.Errorf("no %s box at %d: %w", want, at, err)
		}
		size := int64(binary.BigEndian.Uint32(h[:4]))
		if string(h[4:]) != want || size < 8 {
			return 0, fmt.Errorf("no %s box at %d", want, at)
		}
		at += size
	}
	return at, nil
}

// reorder is how many packets ffprobe may hand over before one that comes
// earlier in the file: it goes by time, not by place.
const reorder = 1 << 14

// layout has ffprobe list the packets of input, and puts them together into
// fragments: the samples of one fragment lie one after the other in its
// mdat box, and its moof box lies between it and the last one.
func (t *Tools) layout(ctx context.Context, input string, stdin io.Reader, init int64, streams []Stream) (Layout, error) {
	lead := -1
	timeBase := map[int][2]int64{}
	for _, s := range streams {
		var num, den int64
		if _, err := fmt.Sscanf(s.TimeBase, "%d/%d", &num, &den); err != nil || num <= 0 || den <= 0 {
			return Layout{}, fmt.Errorf("stream %d has the time base %q", s.Index, s.TimeBase)
		}
		timeBase[s.Index] = [2]int64{num, den}
		if lead < 0 || s.Type == "video" && !isVideo(streams, lead) {
			lead = s.Index
		}
	}
	if lead < 0 {
		return Layout{}, errors.New("there are no tracks in the file")
	}
	b := builder{l: Layout{Init: init}, pending: init, chunk: -1, lead: lead, timeBase: timeBase}
	var queue byPlace
	err := t.each(ctx, stdin, func(line string) error {
		p, err := parsePacket(line)
		if err != nil {
			return err
		}
		heap.Push(&queue, p)
		if queue.Len() > reorder {
			return b.add(heap.Pop(&queue).(packet))
		}
		return nil
	}, "-hide_banner", "-loglevel", "error", "-protocol_whitelist", "file,pipe", "-f", string(MP4),
		"-show_entries", "packet=stream_index,dts,duration,size,pos", "-of", "compact=nk=0", "-i", input)
	for err == nil && queue.Len() > 0 {
		err = b.add(heap.Pop(&queue).(packet))
	}
	if err != nil {
		return Layout{}, err
	}
	return b.finish()
}

func isVideo(streams []Stream, index int) bool {
	for _, s := range streams {
		if s.Index == index {
			return s.Type == "video"
		}
	}
	return false
}

// each runs ffprobe and hands each line it writes to line.
func (t *Tools) each(ctx context.Context, stdin io.Reader, line func(string) error, args ...string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var stderr tail
	cmd := exec.CommandContext(ctx, t.ffprobe, args...)
	cmd.Env, cmd.Stdin, cmd.Stderr = t.env, stdin, &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // as in Start
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("ffprobe: %w", err)
	}
	s := bufio.NewScanner(out)
	var failed error
	for failed == nil && s.Scan() {
		failed = line(s.Text())
	}
	if failed == nil {
		failed = s.Err()
	}
	if failed != nil {
		cancel()
	}
	err = cmd.Wait()
	if failed != nil {
		return failed
	}
	if err != nil {
		return fmt.Errorf("ffprobe: %w: %s", context.Cause(ctx), &stderr)
	}
	return nil
}

type packet struct {
	stream        int
	dts, duration int64
	size, pos     int64
}

// parsePacket reads a line like
// "packet|stream_index=0|dts=0|duration=512|size=9028|pos=2575".
func parsePacket(line string) (packet, error) {
	fields := strings.Split(line, "|")
	if len(fields) == 0 || fields[0] != "packet" {
		return packet{}, fmt.Errorf("ffprobe wrote %q", line)
	}
	var p packet
	var got int
	for _, f := range fields[1:] {
		k, v, _ := strings.Cut(f, "=")
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return packet{}, fmt.Errorf("ffprobe wrote %q", line)
		}
		switch k {
		case "stream_index":
			p.stream = int(n)
		case "dts":
			p.dts = n
		case "duration":
			p.duration = n
		case "size":
			p.size = n
		case "pos":
			p.pos = n
		default:
			continue
		}
		got++
	}
	if got != 5 || p.size < 0 || p.pos < 0 || p.duration < 0 {
		return packet{}, fmt.Errorf("ffprobe wrote %q", line)
	}
	return p, nil
}

// byPlace is a heap of packets by where they are in the file.
type byPlace []packet

func (q byPlace) Len() int           { return len(q) }
func (q byPlace) Less(i, j int) bool { return q[i].pos < q[j].pos }
func (q byPlace) Swap(i, j int)      { q[i], q[j] = q[j], q[i] }
func (q *byPlace) Push(x any)        { *q = append(*q, x.(packet)) }
func (q *byPlace) Pop() any {
	old := *q
	p := old[len(old)-1]
	*q = old[:len(old)-1]
	return p
}

// builder puts packets together into fragments, in the order they lie in.
type builder struct {
	l        Layout
	pending  int64 // where the next fragment starts
	chunk    int64 // where the samples of the current fragment end; -1: none yet
	hasLead  bool  // the current one has a sample of the lead track
	start    time.Duration
	lead     int
	timeBase map[int][2]int64
}

func (b *builder) add(p packet) error {
	tb, ok := b.timeBase[p.stream]
	if !ok {
		return fmt.Errorf("a packet of stream %d, which isn't in the file", p.stream)
	}
	if b.chunk >= 0 && p.pos < b.chunk {
		return fmt.Errorf("a packet at %d is out of order", p.pos)
	}
	if b.chunk >= 0 && p.pos != b.chunk {
		if err := b.close(); err != nil {
			return err
		}
	}
	if b.chunk < 0 {
		b.hasLead = false
	}
	start, ok1 := toTime(p.dts, tb)
	end, ok2 := toTime(p.dts+p.duration, tb)
	if !ok1 || !ok2 {
		return errors.New("a packet's times make no sense")
	}
	if p.stream == b.lead && !b.hasLead {
		b.hasLead, b.start = true, start
	}
	b.l.Samples++
	b.l.End = max(b.l.End, end)
	b.chunk = p.pos + p.size
	return nil
}

// close ends the samples of a fragment. Without the lead track they're the
// rest of the last one's sound.
func (b *builder) close() error {
	var last *Fragment
	if n := len(b.l.Fragments); n > 0 {
		last = &b.l.Fragments[n-1]
	}
	switch {
	case b.hasLead:
		if last != nil {
			if last.Duration = b.start - last.Start; last.Duration <= 0 {
				return fmt.Errorf("the fragment at %d goes back in time", b.pending)
			}
		}
		b.l.Fragments = append(b.l.Fragments, Fragment{Offset: b.pending, Size: b.chunk - b.pending, Start: b.start})
		b.pending = b.chunk
	case last != nil:
		last.Size = b.chunk - last.Offset
		b.pending = b.chunk
	}
	b.chunk = -1
	return nil
}

func (b *builder) finish() (Layout, error) {
	if b.chunk >= 0 {
		if err := b.close(); err != nil {
			return Layout{}, err
		}
	}
	if n := len(b.l.Fragments); n > 0 {
		last := &b.l.Fragments[n-1]
		if last.Duration = b.l.End - last.Start; last.Duration <= 0 {
			return Layout{}, errors.New("there is nothing in the last fragment")
		}
	}
	b.l.Fragments = slices.Clip(b.l.Fragments)
	return b.l, nil
}

// toTime turns units of a time base into a time, as exactly as it can.
func toTime(units int64, tb [2]int64) (time.Duration, bool) {
	if units < 0 || units > math.MaxInt64/tb[0] {
		return 0, false
	}
	units *= tb[0]
	sec, rest := units/tb[1], units%tb[1]
	if sec > math.MaxInt64/int64(2*time.Second) {
		return 0, false
	}
	return time.Duration(sec)*time.Second + time.Duration(rest)*time.Second/time.Duration(tb[1]), true
}

// files reads files one after the other, each opened only when its turn
// comes: a run has thousands.
type files struct {
	names []string
	cur   *os.File
}

func (f *files) Read(b []byte) (int, error) {
	for {
		if f.cur == nil {
			if len(f.names) == 0 {
				return 0, io.EOF
			}
			var err error
			if f.cur, err = os.Open(f.names[0]); err != nil {
				return 0, err
			}
			f.names = f.names[1:]
		}
		n, err := f.cur.Read(b)
		if err == io.EOF {
			f.cur.Close()
			f.cur = nil
			if n == 0 {
				continue
			}
			err = nil
		}
		return n, err
	}
}

func (f *files) Close() error {
	if f.cur != nil {
		return f.cur.Close()
	}
	return nil
}
