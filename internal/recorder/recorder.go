// Package recorder captures a channel to a folder: it feeds a source to
// ffmpeg, starts a new run wherever the stream breaks or changes, and keeps
// track of what's missing (spec §6.2, §6.3). Scheduling is the caller's job.
package recorder

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/ralph/fibre-recorder/internal/clock"
	"github.com/ralph/fibre-recorder/internal/ffmpeg"
	"github.com/ralph/fibre-recorder/internal/source"
	"github.com/ralph/fibre-recorder/internal/subtitles"
)

// Runner is ffmpeg: *ffmpeg.Tools.
type Runner interface {
	Probe(format ffmpeg.Format, parts ...[]byte) ([]ffmpeg.Stream, error)
	Start(dir string, tracks []ffmpeg.Track) (ffmpeg.Process, error)
	Cut(dir string, s ffmpeg.CutStreams) (ffmpeg.Cutter, error)
}

// Recorder captures recordings. All fields but Fetch are required.
type Recorder struct {
	Runner Runner
	Clock  clock.Clock
	Log    *slog.Logger
	// Free is how much space is left where path is: fsutil.Free.
	Free func(path string) (int64, error)
	// Reserve is the free space below which capture stops.
	Reserve int64
	// Tolerance is how much may be missing from a complete recording.
	Tolerance time.Duration
	// Proxy lets ffmpeg read HLS streams itself: *egress.Proxy.
	Proxy Granter
	// Fetch loads the subtitles of HLS streams: *egress.Client. Optional:
	// without it, there are none.
	Fetch subtitles.Fetcher
}

// Granter gives an ffmpeg process its way out (plan "ffmpeg first",
// decision 1): the proxy's address with credentials of its own, the
// playlist it serves it at egress.PlaylistURL, and revoke.
type Granter interface {
	Grant(playlist []byte, header http.Header) (proxyURL string, revoke func())
}

// Job is a recording to capture.
type Job struct {
	// Dir is the recording's folder. If it has runs already, from before a
	// restart, capture goes on after them. If End has passed meanwhile, it
	// only ends the playlist and judges what is there.
	Dir string
	// Start and End are the effective ones, with padding. Capture begins
	// at once, so call Start up to half a minute early: what arrives
	// before Start is kept.
	Start, End time.Time
	// Resumed means that there is media in Dir already: it's waited for a
	// while if it's missing.
	Resumed bool
	// Source is closed at the end. It may be nil once End has passed.
	Source source.Source
	// Event hears what happens, in order, and mustn't block. Optional.
	Event func(Event)
}

// Event is something worth telling about a recording.
type Event struct {
	At     time.Time
	Kind   EventKind
	Detail map[string]any
}

// EventKind is what happened (spec §4).
type EventKind string

const (
	Started        EventKind = "started"
	Gap            EventKind = "gap"             // seconds
	Reconnected    EventKind = "reconnected"     // after: what went wrong
	PartStarted    EventKind = "part_started"    // the format changed
	AudioConverted EventKind = "audio_converted" // codec, language
	TrackSkipped   EventKind = "track_skipped"   // type, codec, language, why
	// SubtitlesMissing: they, or some of them, aren't recorded.
	SubtitlesMissing EventKind = "subtitles_missing" // language, why
)

// Outcome is how a recording ended.
type Outcome string

const (
	Completed Outcome = "completed"
	Partial   Outcome = "partial"
	Failed    Outcome = "failed" // there is nothing to play
)

// Reason is why a recording isn't complete (spec §4).
type Reason string

const (
	LateStart         Reason = "late_start"
	Gaps              Reason = "gaps"
	StoppedByUser     Reason = "stopped_by_user"
	DiskFull          Reason = "disk_full"
	SourceUnavailable Reason = "source_unavailable"
	UnsupportedFormat Reason = "unsupported_format"
	Internal          Reason = "internal"
)

// Phase is how the stream of a running capture is doing.
type Phase string

const (
	Connecting  Phase = "connecting"  // for the first time
	Capturing   Phase = "capturing"   // media are coming
	Interrupted Phase = "interrupted" // it broke, or didn't work at all, and is tried again
)

// Status is what has been captured so far.
type Status struct {
	Phase    Phase
	Duration time.Duration
	Bytes    int64
	Tracks   []Track // of the last run; nil: there is no media yet
	// ApplePlayable means that Apple's players can play all of it.
	ApplePlayable bool
}

// Result is what a capture came to.
type Result struct {
	Status
	// Interrupted means that the context was cancelled. The recording isn't
	// over: the same Job goes on with it. Outcome and Reasons are empty.
	Interrupted bool
	Outcome     Outcome
	Reasons     []Reason
	Missing     time.Duration
	End         time.Time // the one it had; SetEnd may have come too late
	Err         error     // the last thing that went wrong, if anything did
}

// Capture is a running capture.
type Capture struct {
	mu      sync.Mutex
	end     time.Time
	stopped bool
	status  Status

	done   chan struct{}
	result Result
}

// Start begins to capture and returns at once. Cancelling ctx ends the
// capture so that it can go on later.
func (r *Recorder) Start(ctx context.Context, job Job) *Capture {
	c := &Capture{end: job.End, status: Status{Phase: Connecting}, done: make(chan struct{})}
	go func() {
		defer close(c.done)
		c.result = capture(ctx, r, job, c)
	}()
	return c
}

// SetEnd moves the end. It may come too late: see Result.End.
func (c *Capture) SetEnd(end time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.end = end
}

// Stop ends the recording now, for the user.
func (c *Capture) Stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopped = true
}

func (c *Capture) target() (end time.Time, stopped bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.end, c.stopped
}

// setStatus stores what has been captured. The phase has its own way.
func (c *Capture) setStatus(s Status) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s.Phase = c.status.Phase
	c.status = s
}

func (c *Capture) setPhase(p Phase) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status.Phase = p
}

// Status tells how far the capture is.
func (c *Capture) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status
}

// Done is closed at the end, at most about 15 s after Stop, the end of the
// window or the context. Result is valid from then on.
func (c *Capture) Done() <-chan struct{} { return c.done }
func (c *Capture) Result() Result        { return c.result }
