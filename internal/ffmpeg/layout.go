package ffmpeg

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// Layout is how the media of a fragmented MP4 file lies in it, as ffprobe
// tells it: what finalize checks, and what its byte-range index needs.
type Layout struct {
	Init      int64 // the size of the init section (ftyp and moov), at the start
	Streams   []Stream
	Fragments []Fragment
	Media
}

// Media is how much media there is.
type Media struct {
	Samples int64         // pictures and audio frames
	End     time.Duration // of the last one, in decode time
}

// Fragment is a piece of a file that can be decoded on its own, given the
// init section.
type Fragment struct {
	Offset, Size    int64
	Start, Duration time.Duration // of the video, or the first track without one; the last one goes on to the end
}

// Duration is how long the file is.
func (l Layout) Duration() time.Duration { return l.End - l.Fragments[0].Start }

// Layout reads a file made by Join. Go reads only the sizes of the boxes at
// its start and end, where the init section and the last fragment end:
// ffprobe doesn't tell.
func (t *Tools) Layout(ctx context.Context, path string) (Layout, error) {
	f, err := os.Open(path)
	if err != nil {
		return Layout{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return Layout{}, err
	}
	size, err := initSize(f)
	if err != nil {
		return Layout{}, err
	}
	if size > min(fi.Size(), maxInit) {
		return Layout{}, fmt.Errorf("the init section would have %d bytes", size)
	}
	init := make([]byte, size)
	if _, err := f.ReadAt(init, 0); err != nil {
		return Layout{}, err
	}
	streams, err := t.probe(ctx, MP4, init)
	if err != nil {
		return Layout{}, err
	}
	end, err := mediaEnd(f, fi.Size())
	if err != nil {
		return Layout{}, err
	}
	l, err := t.layout(ctx, "file:"+path, nil, size, []int64{end}, streams)
	if err == nil && len(l.Fragments) == 0 {
		err = errors.New("there are no fragments in the file")
	}
	return l, err
}

// maxInit is more than the init section of any file made by Join needs.
const maxInit = 16 << 20

// File is a file of a known size.
type File struct {
	Path string
	Size int64
}

// Measure counts the samples of a run, given its init section and its
// segments in order, and tells when the last one ends. Each segment must
// have samples, and they must reach to its end.
func (t *Tools) Measure(ctx context.Context, init []byte, segments []File) (Media, error) {
	streams, err := t.probe(ctx, MP4, init)
	if err != nil {
		return Media{}, err
	}
	ends := make([]int64, len(segments))
	at := int64(len(init))
	for i, s := range segments {
		at += s.Size
		ends[i] = at
	}
	in := &files{ctx: ctx, list: segments}
	defer in.Close()
	l, err := t.layout(ctx, "pipe:0", io.MultiReader(bytes.NewReader(init), in), 0, ends, streams)
	switch {
	case in.err != nil: // ffprobe can't tell why its input ended
		err = in.err
	case err == nil && len(in.list) > 0:
		err = errors.New("ffprobe stopped before the end")
	}
	return l.Media, err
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
// earlier in the input. Even with -interleaved_read 0 it hands over the
// first picture of a fragment before the last sound of the one before.
const reorder = 1 << 14

// mediaEnd is where the last fragment of a file ends: before the mfra box
// that ffmpeg writes at the end for seeking, whose size its last 16 bytes
// (an mfro box) tell.
func mediaEnd(r io.ReaderAt, size int64) (int64, error) {
	var mfro [16]byte
	if _, err := r.ReadAt(mfro[:], size-16); err != nil || string(mfro[4:8]) != "mfro" || binary.BigEndian.Uint32(mfro[:4]) != 16 {
		return size, nil // without one
	}
	mfra := int64(binary.BigEndian.Uint32(mfro[12:]))
	var h [8]byte
	if mfra < 24 || mfra > size {
		return 0, fmt.Errorf("the mfra box would have %d bytes", mfra)
	}
	if _, err := r.ReadAt(h[:], size-mfra); err != nil || string(h[4:]) != "mfra" || int64(binary.BigEndian.Uint32(h[:4])) != mfra {
		return 0, errors.New("no mfra box where mfro says")
	}
	return size - mfra, nil
}

// layout has ffprobe list the packets of input, puts them in the order they
// lie in, and puts them together into fragments: the samples of one
// fragment lie one after the other in its mdat box, and its moof box lies
// between them and the last fragment's, as Join writes them. ends are where
// the input's parts end (a file, or the segments of a run): the samples of
// each reach to its end, so a part that is cut off or lacks its samples
// doesn't pass.
func (t *Tools) layout(ctx context.Context, input string, stdin io.Reader, init int64, ends []int64, streams []Stream) (Layout, error) {
	if len(streams) == 0 {
		return Layout{}, errors.New("there are no tracks in the file")
	}
	lead := streams[0].Index // the video, or the first track without one
	for _, s := range streams {
		if s.Type == "video" {
			lead = s.Index
			break
		}
	}
	var timeBase [][2]int64 // by stream; {0, 0}: none
	video := map[int]bool{}
	for _, s := range streams {
		var num, den int64
		if _, err := fmt.Sscanf(s.TimeBase, "%d/%d", &num, &den); err != nil || num <= 0 || den <= 0 || s.Index < 0 {
			return Layout{}, fmt.Errorf("stream %d has the time base %q", s.Index, s.TimeBase)
		}
		if s.Index >= len(timeBase) {
			timeBase = slices.Grow(timeBase, s.Index+1-len(timeBase))[:s.Index+1]
		}
		timeBase[s.Index] = [2]int64{num, den}
		video[s.Index] = s.Type == "video"
	}
	b := builder{l: Layout{Init: init, Streams: streams}, pending: init, chunk: -1, lead: lead,
		leadIsVideo: video[lead], timeBase: timeBase, ends: ends}
	// ffprobe only lists the packets here, and doesn't look into them: a
	// picture with a lost piece is ordinary reception, but decoding or
	// parsing it makes ffprobe complain, which would fail the recording
	// for good (see each).
	args := []string{"-hide_banner", "-loglevel", "error", "-protocol_whitelist", "file,pipe", "-f", string(MP4), "-interleaved_read", "0",
		"-nofind_stream_info", "-fflags", "+noparse",
		"-show_entries", "packet=stream_index,dts,duration,size,pos,flags", "-of", "compact=nk=0", "-i", input}
	var queue byPlace
	err := t.each(ctx, stdin, func(line []byte) error {
		p, err := parsePacket(line)
		if err != nil {
			return err
		}
		queue.push(p)
		if len(queue) > reorder {
			return b.add(queue.pop())
		}
		return nil
	}, args...)
	for err == nil && len(queue) > 0 {
		err = b.add(queue.pop())
	}
	if err != nil {
		return Layout{}, err
	}
	return b.finish()
}

// each runs ffprobe and hands each line it writes to line, which may keep
// it only during the call. ffprobe must not complain: it may end well after
// damaged media.
func (t *Tools) each(ctx context.Context, stdin io.Reader, line func([]byte) error, args ...string) error {
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd, stderr := t.command(ctx, t.ffprobe, "", stdin, args...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("ffprobe: %w", err)
	}
	s := bufio.NewScanner(out)
	var stop error
	for stop == nil && s.Scan() {
		stop = line(s.Bytes())
	}
	if stop == nil {
		stop = s.Err()
	}
	if stop != nil {
		cancel()
	}
	err = cmd.Wait()
	switch {
	case parent.Err() != nil: // a line cut off by the kill isn't the reason
		return failed(parent, t.ffprobe, parent.Err(), stderr)
	case stop != nil:
		return stop
	case err != nil:
		return failed(ctx, t.ffprobe, err, stderr)
	case stderr.String() != "":
		return fmt.Errorf("ffprobe: %s", stderr)
	}
	return nil
}

type packet struct {
	stream        int
	dts, duration int64
	size, pos     int64
	key, corrupt  bool
}

// parsePacket reads a line like
// "packet|stream_index=0|dts=0|duration=512|size=9028|pos=2575|flags=K__".
func parsePacket(line []byte) (packet, error) {
	rest, ok := bytes.CutPrefix(line, []byte("packet|"))
	if !ok {
		return packet{}, fmt.Errorf("ffprobe wrote %q", line)
	}
	var p packet
	var got int
	for len(rest) > 0 {
		var f []byte
		f, rest, _ = bytes.Cut(rest, []byte("|"))
		k, v, _ := bytes.Cut(f, []byte("="))
		if string(k) == "flags" {
			p.key, p.corrupt = bytes.IndexByte(v, 'K') >= 0, bytes.IndexByte(v, 'C') >= 0
			got++
			continue
		}
		n, ok := number(v)
		if !ok {
			return packet{}, fmt.Errorf("ffprobe wrote %q", line)
		}
		switch string(k) {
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
	if got != 6 || p.stream < 0 || p.size < 0 || p.pos < 0 || p.duration < 0 {
		return packet{}, fmt.Errorf("ffprobe wrote %q", line)
	}
	return p, nil
}

// number reads a decimal integer without making a string of it.
func number(b []byte) (int64, bool) {
	neg := len(b) > 0 && b[0] == '-'
	if neg {
		b = b[1:]
	}
	if len(b) == 0 || len(b) > 18 {
		return 0, false
	}
	var n int64
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int64(c-'0')
	}
	if neg {
		n = -n
	}
	return n, true
}

// byPlace is a heap of packets by where they are in the file: a typed one,
// so a packet isn't put in an interface twice on its way through.
type byPlace []packet

func (q *byPlace) push(p packet) {
	*q = append(*q, p)
	h := *q
	for i := len(h) - 1; i > 0; {
		up := (i - 1) / 2
		if h[up].pos <= h[i].pos {
			break
		}
		h[up], h[i] = h[i], h[up]
		i = up
	}
}

func (q *byPlace) pop() packet {
	h := *q
	top := h[0]
	n := len(h) - 1
	h[0] = h[n]
	h = h[:n]
	for i := 0; ; {
		least, l, r := i, 2*i+1, 2*i+2
		if l < n && h[l].pos < h[least].pos {
			least = l
		}
		if r < n && h[r].pos < h[least].pos {
			least = r
		}
		if least == i {
			break
		}
		h[i], h[least] = h[least], h[i]
		i = least
	}
	*q = h
	return top
}

// builder puts packets together into fragments, in the order they lie in.
type builder struct {
	l           Layout
	pending     int64 // where the next fragment starts
	chunk       int64 // where the samples of the current fragment end; -1: none yet
	hasLead     bool  // the current one has a sample of the lead track
	start       time.Duration
	lead        int
	leadIsVideo bool
	timeBase    [][2]int64
	ends        []int64 // where the parts of the input end; nil: not checked
	part        int     // the one the samples are in
	reached     int64   // where the last sample ends
	inPart      bool    // the part has a sample
}

func (b *builder) add(p packet) error {
	var tb [2]int64
	if p.stream < len(b.timeBase) {
		tb = b.timeBase[p.stream]
	}
	if tb[1] == 0 {
		return fmt.Errorf("a packet of stream %d, which isn't in the file", p.stream)
	}
	if p.pos < b.reached {
		return fmt.Errorf("a packet at %d is out of order", p.pos)
	}
	if p.corrupt {
		return fmt.Errorf("the packet at %d is damaged", p.pos)
	}
	if err := b.inParts(p); err != nil {
		return err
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
		if b.leadIsVideo && !p.key {
			return fmt.Errorf("the fragment at %d doesn't start with a keyframe", b.pending)
		}
		b.hasLead, b.start = true, start
	}
	b.l.Samples++
	b.l.End = max(b.l.End, end)
	b.chunk = p.pos + p.size
	b.reached = b.chunk
	return nil
}

// inParts checks that each part of the input has samples that reach to its
// end, up to the one p is in.
func (b *builder) inParts(p packet) error {
	if b.ends == nil {
		return nil
	}
	for b.part < len(b.ends) && p.pos >= b.ends[b.part] {
		if err := b.partDone(); err != nil {
			return err
		}
	}
	if b.part == len(b.ends) || p.pos+p.size > b.ends[b.part] {
		return fmt.Errorf("the packet at %d goes past the end of part %d", p.pos, b.part+1)
	}
	b.inPart = true
	return nil
}

func (b *builder) partDone() error {
	if !b.inPart || b.reached != b.ends[b.part] {
		return fmt.Errorf("part %d has no media up to its end", b.part+1)
	}
	b.part++
	b.inPart = false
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
	if b.ends != nil {
		if b.part == len(b.ends) {
			return Layout{}, errors.New("no part is left") // can't be
		}
		if err := b.partDone(); err != nil {
			return Layout{}, err
		}
		if b.part != len(b.ends) {
			return Layout{}, fmt.Errorf("part %d has no media", b.part+1)
		}
	}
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
// comes (a run has thousands), and only if it has the size it should. It
// stops once ctx ends.
type files struct {
	ctx  context.Context
	list []File
	cur  *os.File
	left int64 // of the current one
	err  error // why it stopped early
}

func (f *files) Read(b []byte) (int, error) {
	if f.err != nil {
		return 0, f.err
	}
	n, err := f.read(b)
	if err != nil && err != io.EOF {
		f.err = err
	}
	return n, err
}

func (f *files) read(b []byte) (int, error) {
	for {
		if err := f.ctx.Err(); err != nil {
			return 0, context.Cause(f.ctx)
		}
		if f.cur == nil {
			if len(f.list) == 0 {
				return 0, io.EOF
			}
			next := f.list[0]
			file, err := os.Open(next.Path)
			if err != nil {
				return 0, err
			}
			if fi, err := file.Stat(); err != nil || fi.Size() != next.Size {
				file.Close()
				return 0, cmp.Or(err, fmt.Errorf("%s has %d bytes instead of %d", filepath.Base(next.Path), fi.Size(), next.Size))
			}
			f.cur, f.left = file, next.Size
		}
		n, err := f.cur.Read(b[:min(int64(len(b)), f.left)])
		f.left -= int64(n)
		if f.left == 0 {
			f.cur.Close()
			f.cur = nil
			f.list = f.list[1:]
			if n == 0 {
				continue
			}
			return n, nil
		}
		if err == io.EOF {
			return n, fmt.Errorf("%s got shorter", filepath.Base(f.list[0].Path))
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
