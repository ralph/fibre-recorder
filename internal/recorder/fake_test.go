package recorder

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/ffmpeg"
	"fibre-recorder/internal/source"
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
	info   source.Info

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

func (s *fakeSource) Info() source.Info { return s.info }
func (s *fakeSource) Close() error      { s.closed++; return nil }

// fakeRunner stands in for ffmpeg: the first word of an init section is the
// codec, the second one the width, and every piece of media becomes a
// segment of the length it names.
type fakeRunner struct {
	mu       sync.Mutex
	started  []*fakeProcess
	inputs   []int         // of each
	slow     time.Duration // to finish
	startErr error
	listErrs int
	atEnd    bool // segments are only listed once it has ended
	jam      int  // the write that gets stuck, from 1, in the first process
}

func (f *fakeRunner) Probe(_ ffmpeg.Format, parts ...[]byte) ([]ffmpeg.Stream, error) {
	s := ffmpeg.Stream{Type: "video", Height: 720, TimeBase: "1/90000"}
	if _, err := fmt.Sscan(strings.Trim(string(parts[0]), ";"), &s.Codec, &s.Width); err != nil {
		return nil, ffmpeg.ErrNoMedia
	}
	return []ffmpeg.Stream{s}, nil
}

func (f *fakeRunner) Start(dir string, inputs []ffmpeg.Format, _ []ffmpeg.Track) (ffmpeg.Process, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startErr != nil {
		return nil, f.startErr
	}
	p := &fakeProcess{dir: dir, slow: f.slow, listErrs: f.listErrs, atEnd: f.atEnd, done: make(chan struct{})}
	if len(f.started) == 0 {
		p.jam = f.jam
	}
	f.started, f.inputs = append(f.started, p), append(f.inputs, len(inputs))
	return p, nil
}

// Cut isn't faked: the fakes have no MPEG-TS that Probe takes.
func (f *fakeRunner) Cut(string, ffmpeg.CutStreams) (ffmpeg.Cutter, error) {
	return nil, errors.New("no cutting in fakes")
}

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

func (p *fakeProcess) Write(_ int, data []byte) error {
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
	if init, rest, ok := strings.Cut(text, ";"); ok {
		os.WriteFile(filepath.Join(p.dir, ffmpeg.InitFile), []byte(init), 0o644)
		text = rest
	}
	for _, f := range strings.Fields(text) {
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

// media is a piece of fMP4 that takes as long to arrive as it lasts.
func media(d time.Duration) step { return format("h264 1280", d) }

func format(init string, d time.Duration) step {
	return step{wait: d, Chunk: source.Chunk{Data: []byte(d.String() + " "), Init: []byte(init + ";"), Duration: d}}
}

func boundary(s step) step { s.Boundary = true; return s }
func reopened(s step) step { s.Boundary, s.GapUnknown = true, true; return s }
func dated(s step, t time.Time) step {
	s.Time = t
	return s
}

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
