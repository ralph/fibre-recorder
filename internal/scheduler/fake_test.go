package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"fibre-recorder/internal/auth"
	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/config"
	"fibre-recorder/internal/egress"
	"fibre-recorder/internal/events"
	"fibre-recorder/internal/finalize"
	"fibre-recorder/internal/fsutil"
	"fibre-recorder/internal/library"
	"fibre-recorder/internal/playback"
	"fibre-recorder/internal/recorder"
	"fibre-recorder/internal/store"

	"github.com/google/uuid"
	"github.com/nats-io/nats-server/v2/server/ats"
)

func TestMain(m *testing.M) {
	// NATS keeps one clock for the whole process: the first server starts
	// its goroutine, the last one stops it. Started here, it's outside the
	// tests' bubbles (synctest), which mustn't keep it when they end.
	ats.Register()
	os.Exit(m.Run())
}

// fakeNet serves playlists and guides by URL, and counts.
type fakeNet struct {
	mu     sync.Mutex
	bodies map[string]string
	loads  map[string]int
}

func (f *fakeNet) Fetch(_ context.Context, req egress.Request) (*egress.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loads[req.URL]++
	u, _ := url.Parse(req.URL)
	b, ok := f.bodies[req.URL]
	if !ok {
		return nil, &egress.Error{URL: "http://iptv.example.invalid/•••", Err: &egress.StatusError{Code: 404}}
	}
	return &egress.Response{Body: io.NopCloser(strings.NewReader(b)), URL: u, Status: 200}, nil
}

// count is how often url was loaded.
func (f *fakeNet) count(url string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loads[url]
}

const (
	listURL  = "http://iptv.example.invalid/get.php?password=hunter2"
	guideURL = "http://iptv.example.invalid/xmltv.php?password=hunter2"
)

// fakeCapture stands in for a recorder.Capture. It has media from the start
// unless dead, and takes lag to end.
type fakeCapture struct {
	job     recorder.Job
	mu      sync.Mutex
	end     time.Time
	stopped bool
	dead    bool
	deaf    bool // SetEnd comes too late
	began   time.Time
	ended   time.Time
	done    chan struct{}
	res     recorder.Result
}

func (c *fakeCapture) SetEnd(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.deaf {
		c.end = t
	}
}
func (c *fakeCapture) Stop()                   { c.mu.Lock(); defer c.mu.Unlock(); c.stopped = true }
func (c *fakeCapture) Done() <-chan struct{}   { return c.done }
func (c *fakeCapture) Result() recorder.Result { return c.res }
func (c *fakeCapture) Status() recorder.Status {
	if c.dead {
		return recorder.Status{Phase: recorder.Interrupted}
	}
	d := time.Since(c.began)
	return recorder.Status{Phase: recorder.Capturing, Duration: d, Bytes: int64(d.Seconds()) * 1000, ApplePlayable: true, Tracks: []recorder.Track{{Format: recorder.Format{Type: "video", Codec: "h264", Width: 1280}}}}
}

func (c *fakeCapture) run(ctx context.Context, lag time.Duration) {
	defer close(c.done)
	defer func() { c.ended = time.Now() }()
	past := !time.Now().Before(c.job.End)
	runs, _ := recorder.LoadRuns(c.job.Dir)
	before := len(runs) > 0
	if !c.dead && !past {
		writeRun(c.job.Dir)
		c.job.Event(recorder.Event{At: time.Now(), Kind: recorder.Started})
	} else if past && !before {
		c.dead = true
	}
	for {
		c.mu.Lock()
		over := c.stopped || !time.Now().Before(c.end)
		stopped, end := c.stopped, c.end
		c.mu.Unlock()
		if over || ctx.Err() != nil {
			if !past {
				time.Sleep(lag)
			}
			c.res = recorder.Result{Status: c.Status(), Interrupted: ctx.Err() != nil && !over, Outcome: recorder.Completed, End: end}
			switch {
			case c.dead:
				c.res.Outcome, c.res.Reasons, c.res.Err = recorder.Failed, []recorder.Reason{recorder.SourceUnavailable}, errors.New("the server answered 404")
			case c.began.Sub(c.job.Start) > 10*time.Second && !before:
				c.res.Outcome, c.res.Reasons = recorder.Partial, []recorder.Reason{recorder.LateStart}
			}
			if stopped {
				c.res.Reasons = append(c.res.Reasons, recorder.StoppedByUser)
				c.res.Outcome = recorder.Partial
				if c.dead {
					c.res.Outcome = recorder.Failed
				}
			}
			return
		}
		select {
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
		}
	}
}

// writeRun puts a run into a recording's folder.
func writeRun(dir string) {
	run := filepath.Join(dir, "runs", "001")
	b, _ := json.Marshal(recorder.Manifest{Version: 1, Segments: []recorder.Segment{{Name: "seg-00000.m4s", Duration: 6, Bytes: 4}}})
	if err := errors.Join(os.MkdirAll(run, 0o755), os.WriteFile(filepath.Join(run, "run.json"), b, 0o644), os.WriteFile(filepath.Join(run, "seg-00000.m4s"), []byte("data"), 0o644),
		os.WriteFile(filepath.Join(dir, recorder.LiveFile), []byte("#EXTINF:6,\n001/seg-00000.m4s\n"), 0o644)); err != nil {
		panic(err)
	}
}

// fakeFinalizer makes a recording's files out of nothing.
type fakeFinalizer struct {
	mu      sync.Mutex
	takes   time.Duration
	pending error         // what it says first,
	waits   time.Duration // and how long it takes to try again
	noThumb bool
	jobs    []finalize.Job
}

func (f *fakeFinalizer) Run(ctx context.Context, j finalize.Job) (finalize.Info, error) {
	f.mu.Lock()
	f.jobs = append(f.jobs, j)
	pending, waits, takes := f.pending, f.waits, f.takes
	f.mu.Unlock()
	if pending != nil {
		j.Pending(pending)
		select {
		case <-time.After(waits):
		case <-ctx.Done():
			return finalize.Info{}, ctx.Err()
		}
	}
	select {
	case <-time.After(takes):
	case <-ctx.Done():
		return finalize.Info{}, ctx.Err()
	}
	info := j.Info
	info.Parts = []finalize.Part{{File: "recording.mp4", StartedAt: time.Now(), Seconds: 60, Bytes: 5}}
	b, _ := json.Marshal(info)
	return info, errors.Join(os.WriteFile(filepath.Join(j.Dir, "recording.mp4"), []byte("video"), 0o644),
		os.WriteFile(filepath.Join(j.Dir, finalize.InfoFile), b, 0o644), os.WriteFile(filepath.Join(j.Dir, finalize.IndexFile), nil, 0o644))
}

func (f *fakeFinalizer) Thumbnail(_ context.Context, dir string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.noThumb {
		return errors.New("no picture")
	}
	return os.WriteFile(filepath.Join(dir, finalize.ThumbnailFile), nil, 0o644)
}

// bench is a scheduler on fake time, with a real database and library, and
// fakes for what records and finalizes. It starts at midnight.
type bench struct {
	*testing.T
	t0   time.Time
	dir  string
	st   *store.Store
	ev   *events.Log
	net  *fakeNet
	lib  *library.Library
	cfg  config.Config
	logs bytes.Buffer
	s    *Scheduler
	stop func()

	list     string            // the playlist's id
	channels map[string]string // name → id

	mu       sync.Mutex
	commits  int // appends left until the power goes, if it's set
	dark     bool
	captures []*fakeCapture
	lag      time.Duration
	dead     bool
	fin      *fakeFinalizer
	viewers  *playback.Sessions
}

// onBench runs a test with two channels, One and Two, in a playlist with a
// guide.
func onBench(t *testing.T, test func(b *bench)) {
	t.Parallel()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		b := &bench{T: t, t0: time.Now().UTC(), dir: dir, net: &fakeNet{bodies: map[string]string{}, loads: map[string]int{}}, cfg: config.Defaults("linux", ""), fin: &fakeFinalizer{takes: time.Second}, channels: map[string]string{}, lag: 2 * time.Second}
		b.cfg.Paths.Recordings = filepath.Join(dir, "recordings")
		if err := os.Mkdir(b.cfg.Paths.Recordings, 0o755); err != nil {
			t.Fatal(err)
		}
		var err error
		if b.st, err = store.Open(t.Context(), filepath.Join(dir, "fr.db"), filepath.Join(dir, "backups")); err != nil {
			t.Fatal(err)
		}
		defer b.st.Close()
		if b.ev, err = events.Open(t.Context(), events.Options{Dir: filepath.Join(dir, "events")}); err != nil {
			t.Fatal(err)
		}
		defer b.ev.Close()
		log := slog.New(slog.NewTextHandler(io.MultiWriter(t.Output(), &b.logs), nil))
		b.lib = library.New(b.st.DB(), clock.Real{}, b.net, b.config, log)
		b.net.bodies[listURL] = "#EXTM3U\n#EXTINF:-1 tvg-id=\"one\",One\nhttp://iptv.example.invalid/1?password=hunter2\n#EXTINF:-1 tvg-id=\"two\",Two\nhttp://iptv.example.invalid/2?password=hunter2\n#EXTINF:-1 tvg-id=\"three\",Three\nhttp://iptv.example.invalid/3?password=hunter2\n"
		b.guide()
		name, list, guide := "List", listURL, guideURL
		p, _, err := b.lib.Add(t.Context(), auth.Admin, library.Input{Name: &name, URL: &list, GuideURL: &guide})
		if err != nil {
			t.Fatal(err)
		}
		b.list = p.ID
		if err := errors.Join(b.lib.RefreshPlaylist(t.Context(), p.ID), b.lib.RefreshGuide(t.Context(), p.ID)); err != nil {
			t.Fatal(err)
		}
		cs, err := b.lib.Channels(t.Context(), auth.Admin, "", "", 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range cs {
			b.channels[c.Name] = c.ID
		}
		b.start()
		defer func() { b.stop() }()
		test(b)
		if strings.Contains(b.logs.String(), "hunter2") {
			t.Error("there's a secret in the log")
		}
	})
}

// config is what the scheduler and the library get.
func (b *bench) config() *config.Config {
	b.mu.Lock()
	defer b.mu.Unlock()
	c := b.cfg
	return &c
}

// set changes settings, also while the scheduler runs.
func (b *bench) set(change func(c *config.Recording)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	change(&b.cfg.Recording)
}

// start starts the scheduler, as after a restart.
func (b *bench) start() {
	b.viewers = playback.New(func() string { return b.cfg.Paths.Recordings }, clock.Real{})
	// The recordings are read for as long as the test runs: also after a
	// stop, they can be looked at.
	var err error
	b.s, err = New(b.Context(), Options{DB: b.st.DB(), Events: b.ev, Clock: clock.Real{}, Log: slog.New(slog.NewTextHandler(io.MultiWriter(b.Output(), &b.logs), nil)),
		Config: b.config, Library: b.lib, Fetch: b.net, Free: fsutil.Free, Finalize: b.fin, Viewers: b.viewers})
	if err != nil {
		b.Fatal(err)
	}
	b.lib.Recordings = b.s
	b.s.statusEvery = time.Minute
	b.s.append = func(ctx context.Context, last uint64, c events.Commit) (uint64, error) {
		b.mu.Lock()
		if b.commits > 0 {
			b.commits--
			b.dark = b.commits == 0
		}
		dark := b.dark
		b.mu.Unlock()
		if dark {
			return 0, errPowerCut
		}
		return b.ev.Append(ctx, last, c)
	}
	b.s.capture = func(ctx context.Context, j recorder.Job) capture {
		c := &fakeCapture{job: j, end: j.End, dead: b.dead, began: time.Now(), done: make(chan struct{})}
		b.mu.Lock()
		b.captures = append(b.captures, c)
		b.mu.Unlock()
		go c.run(ctx, b.lag)
		return c
	}
	ctx, cancel := context.WithCancel(b.Context())
	done := make(chan struct{})
	go func() { defer close(done); b.s.Run(ctx) }()
	b.stop = func() { cancel(); <-done }
	synctest.Wait()
}

var errPowerCut = errors.New("the power is gone")

// crash starts the scheduler again after a power cut: nothing has reached the
// stream since it began.
func (b *bench) crash() {
	b.Helper()
	b.setDark(true)
	b.stop()
	b.setDark(false)
	b.start()
}

func (b *bench) setDark(dark bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.dark, b.commits = dark, 0
}

func (b *bench) isDark() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dark
}

// runLibrary has the library refresh what is due, until stop is called.
func (b *bench) runLibrary() (stop func()) {
	ctx, cancel := context.WithCancel(b.Context())
	done := make(chan struct{})
	go func() { defer close(done); b.lib.Run(ctx) }()
	return func() { cancel(); <-done }
}

// guide sets the guide: "channel start end title", with times like 20:15,
// and loads it if the playlist is there already.
func (b *bench) guide(programmes ...string) {
	b.Helper()
	g := "<tv>"
	for _, p := range programmes {
		f := strings.SplitN(p, " ", 4)
		title, episode, _ := strings.Cut(f[3], "#")
		if episode != "" {
			episode = `<episode-num system="onscreen">` + episode + `</episode-num>`
		}
		g += fmt.Sprintf(`<programme channel="%s" start="%s +0000" stop="%s +0000"><title>%s</title>%s</programme>`, f[0],
			b.at(f[1]).Format("20060102150405"), b.at(f[2]).Format("20060102150405"), title, episode)
	}
	b.net.mu.Lock()
	b.net.bodies[guideURL] = g + "</tv>"
	b.net.mu.Unlock()
	if b.list != "" {
		if err := b.lib.RefreshGuide(b.Context(), b.list); err != nil {
			b.Fatal(err)
		}
	}
}

// at is a time on the first day.
func (b *bench) at(s string) time.Time { return b.t0.Add(at(s).Sub(day)) }

// goTo lets time pass.
func (b *bench) goTo(s string) {
	b.Helper()
	d := time.Until(b.at(s))
	if d < 0 {
		b.Fatalf("it's %v already", time.Now())
	}
	time.Sleep(d)
	synctest.Wait()
}

// skipTo lets time pass without the scheduler, which is faster.
func (b *bench) skipTo(s string) {
	b.Helper()
	b.stop()
	b.goTo(s)
	b.start()
}

// book books a programme of the guide, "One 20:15 Title".
func (b *bench) book(programme string) *Recording {
	b.Helper()
	f := strings.SplitN(programme, " ", 3)
	return b.create(Request{ChannelID: b.channels[f[0]], Programme: &ProgrammeRef{b.at(f[1]), f[2]}})
}

func (b *bench) create(req Request) *Recording {
	b.Helper()
	r, created := b.books(auth.Admin, req)
	if !created {
		b.Fatalf("joined %+v", r)
	}
	return r
}

func (b *bench) get(r *Recording) (*Recording, string) {
	b.Helper()
	got, events, err := b.s.Get(b.Context(), auth.Admin, r.ID)
	if err != nil {
		b.Fatal(err)
	}
	var kinds []string
	for _, e := range events {
		kinds = append(kinds, string(e.Kind))
		if bytes.Contains(e.Detail, []byte("hunter2")) {
			b.Error("there's a secret in an event")
		}
	}
	return got, strings.Join(kinds, " ")
}

// expect checks a recording's status with its reasons, and its events.
func (b *bench) expect(r *Recording, status, events string) *Recording {
	b.Helper()
	time.Sleep(20 * time.Millisecond) // SQLite may be waiting for its lock
	synctest.Wait()
	got, kinds := b.get(r)
	s := string(got.Status())
	for _, r := range got.Reasons {
		s += " " + string(r)
	}
	if s != status {
		b.Errorf("%s is %q, want %q", got.Title, s, status)
	}
	if kinds != events {
		b.Errorf("%s had %q, want %q", got.Title, kinds, events)
	}
	return got
}

// window checks when a recording starts and ends.
func (b *bench) window(r *Recording, want string) {
	b.Helper()
	got, _ := b.get(r)
	if s := got.EffectiveStart.Format(time.TimeOnly) + "-" + got.EffectiveEnd.Format(time.TimeOnly); s != want {
		b.Errorf("%s goes %s, want %s", got.Title, s, want)
	}
}

// files lists a recording's folder.
func (b *bench) files(r *Recording) string {
	got, _ := b.get(r)
	return folderFiles(filepath.Join(b.cfg.Paths.Recordings, got.Dir))
}

func folderFiles(dir string) string {
	var names []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return strings.Join(names, " ")
}

// finalizer changes what the finalizer does.
func (b *bench) finalizer(change func(f *fakeFinalizer)) {
	b.fin.mu.Lock()
	defer b.fin.mu.Unlock()
	change(b.fin)
}

// started returns the captures so far.
func (b *bench) started() []*fakeCapture {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.captures)
}

var errLeft = errors.New("it's still there")

// delete deletes a recording, and returns errLeft if it's tried again later.
func (b *bench) delete(id string) error {
	b.Helper()
	left, err := b.s.Delete(b.Context(), auth.Admin, id)
	if left != nil {
		return errLeft
	}
	return err
}

// happen writes a recording's events on the stream as if the scheduler had
// decided them, and waits until it knows.
func (b *bench) happen(r *Recording, es ...event) {
	b.Helper()
	c := events.Commit{ID: uuid.Must(uuid.NewV7()).String(), By: byRecorder, At: b.s.now()}
	for _, e := range es {
		data, err := encode(e)
		if err != nil {
			b.Fatal(err)
		}
		c.Events = append(c.Events, events.Event{Topic: topic, ID: r.ID, Kind: e.kind(), Data: data})
	}
	for {
		last, err := b.ev.Last(b.Context())
		if err == nil {
			_, err = b.ev.Append(b.Context(), last, c)
		}
		if errors.Is(err, events.ErrConflict) {
			continue // the scheduler wrote meanwhile
		}
		if err == nil {
			err = b.s.Sync(b.Context())
		}
		if err != nil {
			b.Fatal(err)
		}
		return
	}
}

// force changes a recording that the scheduler has read, without an event:
// what no event would do. It's gone after a restart.
func (b *bench) force(r *Recording, change func(r *Recording)) {
	b.s.proj.mu.Lock()
	defer b.s.proj.mu.Unlock()
	change(b.s.proj.recs[r.ID])
}
