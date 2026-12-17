// Package ffmpeg runs ffmpeg and ffprobe: it looks at media, decides which
// tracks to record and turns a stream into fMP4 segments. ffmpeg never opens
// the network: it gets its input through pipes (spec §3, §8.2).
package ffmpeg

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/hls"
)

const (
	// maxQueue is how much input may wait for ffmpeg, per input.
	maxQueue = 64 << 20
	// slowAfter is how long Write waits while it's full.
	slowAfter = 10 * time.Second
	// After the end of its input, ffmpeg has finishTime to write the rest,
	// and killTime more once it has been asked to stop (spec §6.3).
	finishTime = 10 * time.Second
	killTime   = 5 * time.Second
)

// ErrSlow means that ffmpeg doesn't take its input.
var ErrSlow = errors.New("ffmpeg doesn't keep up with its input")

// Tools are the installed programs.
type Tools struct {
	ffmpeg, ffprobe string
	env             []string
	clock           clock.Clock
}

// Find looks for ffmpeg and ffprobe in the PATH.
func Find(c clock.Clock) (*Tools, error) {
	// They don't need to know more about us than this.
	t := &Tools{env: []string{"PATH=" + os.Getenv("PATH")}, clock: c}
	var err1, err2 error
	t.ffmpeg, err1 = exec.LookPath("ffmpeg")
	t.ffprobe, err2 = exec.LookPath("ffprobe")
	return t, errors.Join(err1, err2)
}

// Segment is a finished piece of a run.
type Segment struct {
	Name     string
	Duration time.Duration
}

// Process is a running ffmpeg that writes segments to a folder.
type Process interface {
	Pipe
	// Segments are the segments finished so far. They're only ever added
	// to. Not safe for concurrent use.
	Segments() ([]Segment, error)
}

// Pipe is an ffmpeg process that reads its input from pipes.
type Pipe interface {
	// Write hands over input. It copies nothing: don't change data later.
	Write(input int, data []byte) error
	// Finish ends the input. ffmpeg writes what it still has, within 15 s.
	// More than one call is fine, and needed even if Done is closed.
	Finish()
	// Done is closed once ffmpeg has exited. Err then tells why, nil if it
	// was because of Finish and nothing went wrong.
	Done() <-chan struct{}
	Err() error
}

// ErrExited is ffmpeg ending before it was asked to. Reading a URL, it has
// come to the end of the stream if it exits without another error.
var ErrExited = errors.New("exited on its own")

type process struct {
	clock  clock.Clock
	cmd    *exec.Cmd
	dir    string
	inputs []*queue
	stderr tail

	finish   sync.Once
	finished chan struct{}
	stopped  atomic.Bool // Finish stopped it at once: it has no pipe to end
	done     chan struct{}
	err      error // set before done is closed

	listSize int64
	segments []Segment
}

// Start records tracks from MPEG-TS, written to input 0, to segments in
// dir, which must exist.
func (t *Tools) Start(dir string, tracks []Track) (Process, error) {
	p, err := t.start(dir, 1, args(tracks), nil, nil)
	if err != nil {
		return nil, err
	}
	return p, nil
}

// start runs ffmpeg in dir with inputs pipes: pipe:0, then pipe:3 and on.
// What it logs goes through log, if that isn't nil, which passes on what
// is worth keeping for an error. env is added to its environment.
func (t *Tools) start(dir string, inputs int, args []string, log func(keep io.Writer) io.Writer, env []string) (*process, error) {
	p := &process{clock: t.clock, dir: dir, finished: make(chan struct{}), done: make(chan struct{})}
	p.cmd = exec.Command(t.ffmpeg, args...)
	p.cmd.Dir, p.cmd.Env, p.cmd.Stderr = dir, slices.Concat(t.env, env), &p.stderr
	if log != nil {
		p.cmd.Stderr = log(&p.stderr)
	}
	// Its own process group: a Ctrl-C in our terminal mustn't reach it, and
	// what it starts goes with it.
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var ours, theirs []*os.File
	closeAll := func(files []*os.File) {
		for _, f := range files {
			f.Close()
		}
	}
	for i := range inputs {
		r, w, err := os.Pipe()
		if err != nil {
			closeAll(append(ours, theirs...))
			return nil, err
		}
		ours, theirs = append(ours, w), append(theirs, r)
		if i == 0 {
			p.cmd.Stdin = r
		} else {
			p.cmd.ExtraFiles = append(p.cmd.ExtraFiles, r)
		}
	}
	err := p.cmd.Start()
	closeAll(theirs)
	if err != nil {
		closeAll(ours)
		return nil, fmt.Errorf("ffmpeg: %w", err)
	}
	for _, w := range ours {
		q := &queue{wake: make(chan struct{}, 1), room: make(chan struct{}, 1)}
		p.inputs = append(p.inputs, q)
		go q.copyTo(w, p.done)
	}
	go func() {
		err := p.cmd.Wait()
		select {
		case <-p.finished:
			// After SIGTERM ffmpeg finishes its output and exits with 255,
			// or dies of it if it came while ffmpeg was starting.
			if exit := (*exec.ExitError)(nil); p.stopped.Load() && errors.As(err, &exit) {
				err = nil
			}
		default:
			err = cmp.Or(err, ErrExited)
		}
		if err != nil {
			p.err = fmt.Errorf("ffmpeg: %w: %s", err, &p.stderr)
		}
		close(p.done)
	}()
	return p, nil
}

func (p *process) Done() <-chan struct{} { return p.done }

func (p *process) Err() error {
	select {
	case <-p.done:
		return p.err
	default:
		return nil
	}
}

func (p *process) Write(input int, data []byte) error {
	var slow <-chan time.Time
	for !p.inputs[input].add(data) {
		if slow == nil {
			slow = p.clock.After(slowAfter)
		}
		select {
		case <-p.inputs[input].room:
		case <-p.done:
			return p.err
		case <-slow:
			return ErrSlow
		}
	}
	return nil
}

func (p *process) Finish() {
	p.finish.Do(func() {
		close(p.finished)
		for _, q := range p.inputs {
			q.end()
		}
		if len(p.inputs) == 0 { // it reads a URL: nothing ends unless we say so
			p.stopped.Store(true)
			syscall.Kill(-p.cmd.Process.Pid, syscall.SIGTERM)
		}
		go func() {
			for _, step := range []struct {
				after  time.Duration
				signal syscall.Signal
			}{{finishTime, syscall.SIGTERM}, {killTime, syscall.SIGKILL}} {
				select {
				case <-p.done:
					return
				case <-p.clock.After(step.after):
					syscall.Kill(-p.cmd.Process.Pid, step.signal)
				}
			}
		}()
	})
}

// Segments reads the playlist ffmpeg keeps. It replaces that atomically, and
// names a segment once its file is complete.
func (p *process) Segments() ([]Segment, error) {
	path := filepath.Join(p.dir, listFile)
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) && len(p.segments) == 0 {
		return nil, nil // not yet
	}
	if err != nil || fi.Size() == p.listSize {
		return p.segments, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return p.segments, err
	}
	list, err := hls.Parse(bytes.NewReader(b), &url.URL{Path: "/"})
	if err != nil || list.Media == nil {
		return p.segments, fmt.Errorf("ffmpeg's playlist: %w", cmp.Or(err, errors.New("no media")))
	}
	for _, s := range list.Media.Segments[min(len(p.segments), len(list.Media.Segments)):] {
		p.segments = append(p.segments, Segment{filepath.Base(s.URI), s.Duration})
	}
	p.listSize = int64(len(b))
	return p.segments, nil
}

// queue is the input that waits for ffmpeg. Feeding a pipe directly could
// block for good: ffmpeg may be waiting for the other input.
type queue struct {
	mu    sync.Mutex
	parts [][]byte // the first one may be on its way
	size  int
	ended bool
	wake  chan struct{} // there is something new in it
	room  chan struct{} // something was taken out
}

// add reports false if the queue is full. One part always fits in an empty
// one, and anything in one that has ended: it's dropped.
func (q *queue) add(data []byte) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ended {
		return true
	}
	if q.size > 0 && q.size+len(data) > maxQueue {
		return false
	}
	q.parts, q.size = append(q.parts, data), q.size+len(data)
	signal(q.wake)
	return true
}

func (q *queue) end() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.ended = true
	signal(q.wake)
}

// first is the next part to write.
func (q *queue) first() (part []byte, ok, ended bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.parts) == 0 {
		return nil, false, q.ended
	}
	return q.parts[0], true, q.ended
}

// drop takes the first part out once it's written.
func (q *queue) drop() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.size -= len(q.parts[0])
	q.parts[0] = nil
	q.parts = q.parts[1:]
	signal(q.room)
}

// clear lets go of everything, since nobody will read it.
func (q *queue) clear() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.parts, q.size, q.ended = nil, 0, true
	signal(q.room)
}

func signal(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// copyTo feeds w until the queue has ended and is empty, or ffmpeg is gone.
func (q *queue) copyTo(w io.WriteCloser, done <-chan struct{}) {
	defer q.clear()
	defer w.Close()
	for {
		part, ok, ended := q.first()
		if ok {
			if _, err := w.Write(part); err != nil {
				return // it stopped reading, and Done tells why
			}
			q.drop()
			continue
		}
		if ended {
			return
		}
		select {
		case <-q.wake:
		case <-done:
			return
		}
	}
}

// tail keeps the end of what's written to it.
type tail struct {
	mu sync.Mutex
	b  []byte
}

const maxTail = 4 << 10

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > 2*maxTail {
		t.b = append(t.b[:0], t.b[len(t.b)-maxTail:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(bytes.TrimSpace(t.b[max(0, len(t.b)-maxTail):]))
}
