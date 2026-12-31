package recorder

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/clock"
	"github.com/ralph/fibre-recorder/internal/ffmpeg"
	"github.com/ralph/fibre-recorder/internal/source"
)

// step is what a fake source does on one call of Next: wait, then answer.
type step struct {
	wait time.Duration
	source.Chunk
	err error
}

// fakeSource plays steps. After the last one it waits until it's cancelled,
// or repeats it.
type fakeSource struct {
	steps  []step
	repeat bool

	mu     sync.Mutex
	calls  []time.Time
	closed int
}

func (s *fakeSource) Next(ctx context.Context) (source.Chunk, error) {
	s.mu.Lock()
	s.calls = append(s.calls, time.Now())
	if len(s.steps) == 0 {
		s.mu.Unlock()
		<-ctx.Done()
		return source.Chunk{}, ctx.Err()
	}
	st := s.steps[0]
	if len(s.steps) > 1 || !s.repeat {
		s.steps = s.steps[1:]
	}
	s.mu.Unlock()
	select {
	case <-time.After(st.wait):
		return st.Chunk, st.err
	case <-ctx.Done():
		return source.Chunk{}, ctx.Err()
	}
}

func (s *fakeSource) Close() error { s.closed++; return nil }

// fakeRunner stands in for ffmpeg. Media is "codec width;2s 2s": before the
// semicolon its format, then the lengths of its segments, and "+4s" for a
// hole that stage A keeps. Stage A makes a piece of each chunk at once, and
// stage B a segment of each length.
type fakeRunner struct {
	mu       sync.Mutex
	started  []*fakeProcess
	slow     time.Duration // to finish
	startErr error
	listErrs int
	atEnd    bool // segments are only listed once it has ended
	jam      int  // the write that gets stuck, from 1, in the first process
	cutters  []*fakeCutter
	urls     []ffmpeg.CutStreams // what stage A was to read itself
	hls      []string            // the pieces it reads there, as fake media
}

func (f *fakeRunner) Probe(_ ffmpeg.Format, parts ...[]byte) ([]ffmpeg.Stream, error) {
	// The video's codec and width, then any sound tracks' codecs. A "?"
	// for a width, or after a codec: packets, but ffprobe can't tell their
	// format.
	format, _, _ := strings.Cut(string(parts[0]), ";")
	fields := strings.Fields(format)
	if len(fields) < 2 {
		return nil, ffmpeg.ErrNoMedia
	}
	s := ffmpeg.Stream{Type: "video", Codec: fields[0], Height: 720, TimeBase: "1/90000", Packets: 1}
	if fields[1] == "?" {
		s.Height = 0
	} else if _, err := fmt.Sscan(fields[1], &s.Width); err != nil {
		return nil, ffmpeg.ErrNoMedia
	}
	out := []ffmpeg.Stream{s}
	for i, f := range fields[2:] {
		a := ffmpeg.Stream{Index: i + 1, ID: i + 1, Type: "audio", Codec: strings.TrimSuffix(f, "?"), TimeBase: "1/90000", Packets: 1}
		if !strings.HasSuffix(f, "?") {
			a.SampleRate, a.Channels = 48000, 2
		}
		out = append(out, a)
	}
	return out, nil
}

func (f *fakeRunner) Start(dir string, _ []ffmpeg.Track) (ffmpeg.Process, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startErr != nil {
		return nil, f.startErr
	}
	p := &fakeProcess{dir: dir, slow: f.slow, listErrs: f.listErrs, atEnd: f.atEnd, done: make(chan struct{})}
	if len(f.started) == 0 {
		p.jam = f.jam
	}
	f.started = append(f.started, p)
	return p, nil
}

// Cut of a URL cuts hls at once, and comes to the end of the stream.
func (f *fakeRunner) Cut(dir string, s ffmpeg.CutStreams) (ffmpeg.Cutter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := &fakeCutter{dir: dir, done: make(chan struct{})}
	if s.URL != "" {
		f.urls = append(f.urls, s)
		for _, m := range f.hls {
			if err := c.Write([]byte(m)); err != nil {
				return nil, err
			}
		}
		c.err = io.EOF
		c.Finish()
	}
	f.cutters = append(f.cutters, c)
	return c, nil
}

// fakeProxy counts grants.
type fakeProxy struct {
	mu               sync.Mutex
	granted, revoked int
	header           http.Header // of the last grant
}

func (p *fakeProxy) Grant(_ []byte, header http.Header) (string, func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.granted++
	p.header = header
	return "http://ada:secret@127.0.0.1:1", func() { p.mu.Lock(); p.revoked++; p.mu.Unlock() }
}

// fakeCutter is stage A: each chunk is a piece of its own.
type fakeCutter struct {
	dir   string
	clock ffmpeg.Clock
	done  chan struct{}

	mu     sync.Mutex
	once   sync.Once
	pieces []ffmpeg.Piece
	taken  int
	at     time.Duration
	err    error
}

func (c *fakeCutter) Write(data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, rest, _ := strings.Cut(string(data), ";")
	var d time.Duration
	for _, f := range strings.Fields(rest) {
		n, err := time.ParseDuration(f)
		if err != nil {
			panic(err)
		}
		if strings.HasPrefix(f, "+") {
			c.at += n
		} else {
			d += n
		}
	}
	name := fmt.Sprintf("piece-%06d.ts", len(c.pieces))
	if err := os.WriteFile(filepath.Join(c.dir, name), data, 0o644); err != nil {
		return err
	}
	c.pieces = append(c.pieces, ffmpeg.Piece{Name: name, Start: c.at, End: c.at + d})
	c.at += d
	return nil
}

func (c *fakeCutter) Pieces() ([]ffmpeg.Piece, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.pieces[c.taken:]
	c.taken = len(c.pieces)
	return out, nil
}

func (c *fakeCutter) Grew() bool            { return false }
func (c *fakeCutter) Clock() ffmpeg.Clock   { return c.clock }
func (c *fakeCutter) Finish()               { c.once.Do(func() { close(c.done) }) }
func (c *fakeCutter) Done() <-chan struct{} { return c.done }
func (c *fakeCutter) Err() error            { return c.err }

type fakeProcess struct {
	dir  string
	slow time.Duration
	done chan struct{}

	mu       sync.Mutex
	once     sync.Once
	err      error
	segments []ffmpeg.Segment
	seen     int
	atEnd    bool
	jam      int
	listErrs int // how often the list can't be read once it's done
}

func (p *fakeProcess) Write(data []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.done:
		return p.err
	default:
	}
	if p.jam--; p.jam == 0 {
		time.Sleep(10 * time.Second)
		return ffmpeg.ErrSlow
	}
	text := string(data)
	if format, rest, ok := strings.Cut(text, ";"); ok {
		os.WriteFile(filepath.Join(p.dir, ffmpeg.InitFile), []byte(format), 0o644)
		text = rest
	}
	for _, f := range strings.Fields(text) {
		if strings.HasPrefix(f, "+") {
			continue // a hole
		}
		d, err := time.ParseDuration(f)
		if err != nil {
			panic(err)
		}
		name := fmt.Sprintf("seg-%05d.m4s", len(p.segments))
		os.WriteFile(filepath.Join(p.dir, name), []byte(f), 0o644)
		p.segments = append(p.segments, ffmpeg.Segment{Name: name, Duration: d})
	}
	return nil
}

func (p *fakeProcess) Finish() {
	p.once.Do(func() { time.AfterFunc(p.slow, func() { close(p.done) }) })
}

// crash makes the process exit without its last segment.
func (p *fakeProcess) crash(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.once.Do(func() { p.err = err; close(p.done) })
}

func (p *fakeProcess) Done() <-chan struct{} { return p.done }
func (p *fakeProcess) Err() error {
	select {
	case <-p.done:
		return p.err
	default:
		return nil
	}
}

func (p *fakeProcess) Segments() ([]ffmpeg.Segment, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.done:
		if p.listErrs > 0 {
			p.listErrs--
			return p.segments[:p.seen], errors.New("too many open files")
		}
	default:
		if p.atEnd {
			return nil, nil
		}
	}
	p.seen = len(p.segments)
	return p.segments, nil
}

// media is a piece of media that takes as long to arrive as it lasts.
func media(d time.Duration) step { return format("h264 1280", d) }

// format is media of a format that came once it was over: it started d
// before it came.
func format(f string, d time.Duration) step {
	return step{wait: d, Chunk: source.Chunk{Data: []byte(f + ";" + d.String() + " "), Behind: d}}
}

func boundary(s step) step { s.Boundary = true; return s }
func reopened(s step) step { s.Boundary, s.GapUnknown = true, true; return s }

func times(n int, s step) []step {
	out := make([]step, n)
	for i := range out {
		out[i] = s
	}
	return out
}

func failure(wait time.Duration) step {
	return step{wait: wait, err: errors.New("connection refused")}
}

func steps(parts ...any) (out []step) {
	for _, p := range parts {
		switch p := p.(type) {
		case step:
			out = append(out, p)
		case []step:
			out = append(out, p...)
		}
	}
	return out
}

// bench is a capture on fake time.
type bench struct {
	t      *testing.T
	start  time.Time
	runner *fakeRunner
	src    *fakeSource
	rec    *Recorder
	job    Job
	events []string
	free   int64
}

func newBench(t *testing.T, dir string, window time.Duration, s []step) *bench {
	b := &bench{t: t, start: time.Now(), runner: &fakeRunner{}, src: &fakeSource{steps: s}, free: 100}
	b.rec = &Recorder{
		Runner: b.runner, Clock: clock.Real{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Free: func(string) (int64, error) { return b.free, nil }, Reserve: 10, Tolerance: 10 * time.Second,
	}
	b.job = Job{Dir: dir, Start: b.start, End: b.start.Add(window), Source: b.src, Event: func(e Event) {
		s := string(e.Kind)
		if e.Detail != nil {
			s += " " + strings.TrimPrefix(fmt.Sprint(e.Detail), "map")
		}
		b.events = append(b.events, s)
	}}
	return b
}

func (b *bench) run() Result {
	c := b.rec.Start(b.t.Context(), b.job)
	<-c.Done()
	return c.Result()
}

func (b *bench) playlist() string {
	b.t.Helper()
	out, err := os.ReadFile(filepath.Join(b.job.Dir, LiveFile))
	if err != nil {
		b.t.Fatal(err)
	}
	return string(out)
}

func (b *bench) expect(res Result, outcome Outcome, reasons string, events ...string) {
	b.t.Helper()
	if got := strings.Trim(fmt.Sprint(res.Reasons), "[]"); res.Outcome != outcome || got != reasons {
		b.t.Errorf("%s (%s), want %s (%s); error %v, missing %v", res.Outcome, got, outcome, reasons, res.Err, res.Missing)
	}
	if got, want := strings.Join(b.events, "\n"), strings.Join(events, "\n"); got != want {
		b.t.Errorf("events:\n%s\nwant:\n%s", got, want)
	}
}
