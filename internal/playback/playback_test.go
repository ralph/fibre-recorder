package playback

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/clock"
)

var t0 = time.Date(2026, 12, 13, 20, 0, 0, 0, time.UTC)

const (
	dir     = "2026/One - Film"
	running = "#EXTM3U\n#EXTINF:6,\n001/seg-00000.m4s\n"
	over    = running + "#EXT-X-ENDLIST\n"
)

type bench struct {
	*testing.T
	*Sessions
	clk  *clock.Fake
	root string
}

func newBench(t *testing.T) *bench {
	b := &bench{T: t, clk: clock.NewFake(t0), root: filepath.Join(t.TempDir(), "recordings")}
	b.Sessions = New(func() string { return b.root }, b.clk)
	return b
}

// write puts a file into the recording's folder.
func (b *bench) write(name, text string) {
	b.Helper()
	path := filepath.Join(b.root, dir, name)
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(text), 0o644)); err != nil {
		b.Fatal(err)
	}
}

func (b *bench) create(device string) Session {
	b.Helper()
	s, err := b.Create(Recording{"r1", dir}, device)
	if err != nil {
		b.Fatal(err)
	}
	return s
}

// read is the content of a session's file, or the error.
func (b *bench) read(s Session, name string) string {
	f, err := b.File(s.Token, name, func() {})
	if err != nil {
		return err.Error()
	}
	defer f.Close()
	text, err := io.ReadAll(f)
	if err != nil {
		return err.Error()
	}
	return string(text)
}

func (b *bench) expect(s Session, files map[string]string) {
	b.Helper()
	for name, want := range files {
		if got := b.read(s, name); got != want {
			b.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}

// Who watches while it's recorded keeps the runs; who comes later gets the
// files.
func TestRunsThenFiles(t *testing.T) {
	b := newBench(t)
	for _, text := range []string{"", "#EXTM3U\n"} {
		if text != "" {
			b.write("runs/live.m3u8", text)
		}
		if _, err := b.Create(Recording{"r1", dir}, ""); !errors.Is(err, ErrNoMedia) {
			t.Errorf("without media: %v", err)
		}
	}
	if b.RunsPlayed("r1") {
		t.Error("what isn't there is watched")
	}
	b.write("runs/live.m3u8", running)
	b.write("runs/001/seg-00000.m4s", "media")
	b.write("runs/001/init.mp4", "init")
	b.write("runs/001/run.json", "{}")
	b.write("secret", "secret")
	if err := os.Symlink(filepath.Join(b.root, dir, "secret"), filepath.Join(b.root, dir, "runs/001/seg-00001.m4s")); err != nil {
		t.Fatal(err)
	}
	live := b.create("")
	if !live.Live || !live.Expires.Equal(t0.Add(6*time.Hour)) || len(live.Token) < 26 {
		t.Errorf("%+v", live)
	}
	runs := map[string]string{"index.m3u8": running, "001/seg-00000.m4s": "media", "001/init.mp4": "init",
		"001/seg-00009.m4s": "not found", "001/run.json": "not found", "recording.mp4": "not found", "secret": "not found", "live.m3u8": "not found",
		"runs/live.m3u8": "not found", "../secret": "not found", "001/../../secret": "not found", "001": "not found", "": "not found", "/": "not found"}
	b.expect(live, runs)
	if got := b.read(live, "001/seg-00001.m4s"); got == "secret" {
		t.Error("a link leads out of the folder")
	}
	b.expect(Session{Token: live.Token + "x"}, map[string]string{"index.m3u8": "not found"})

	b.write("runs/live.m3u8", over)
	if s := b.create(""); s.Live {
		t.Error("it's over, but live")
	}
	b.write("index.m3u8", "index")
	b.write("recording.mp4", "video")
	b.write("thumbnail.jpg", "picture")
	files := b.create("")
	if files.Live {
		t.Error("it's finished, but live")
	}
	b.expect(files, map[string]string{"index.m3u8": "index", "recording.mp4": "video", "part1.mp4": "not found", "thumbnail.jpg": "not found", "001/seg-00000.m4s": "not found"})
	runs["index.m3u8"], runs["recording.mp4"] = over, "video"
	b.expect(live, runs)

	if !b.RunsPlayed("r1") || b.RunsPlayed("r2") {
		t.Error("the runs are watched")
	}
	if err := os.Mkdir(filepath.Join(b.root, dir, "part7.mp4"), 0o755); err != nil {
		t.Fatal(err)
	}
	b.expect(files, map[string]string{"part7.mp4": "not found"})
	f, _, err := b.Thumbnail(dir)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, _, err := b.Thumbnail("2026/Other"); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
}

// Nothing outside of the recordings can be played, whatever the database says.
func TestOtherFolders(t *testing.T) {
	b := newBench(t)
	b.write("index.m3u8", "index")
	outside := filepath.Join(b.root, "..", "outside")
	if err := errors.Join(os.Mkdir(outside, 0o755), os.WriteFile(filepath.Join(outside, "index.m3u8"), nil, 0o644),
		os.WriteFile(filepath.Join(b.root, "index.m3u8"), nil, 0o644), os.Symlink(outside, filepath.Join(b.root, "link"))); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"", ".", "../outside", "link", "nope"} {
		if s, err := b.Create(Recording{"r1", dir}, ""); err == nil {
			t.Errorf("%q can be played: %+v", dir, s)
		}
	}
	b.create("")
}

func TestExpiry(t *testing.T) {
	b := newBench(t)
	b.write("runs/live.m3u8", over)
	s := b.create("")
	b.clk.Advance(6*time.Hour - time.Second)
	b.expect(s, map[string]string{"index.m3u8": over})
	b.clk.Advance(6*time.Hour - time.Second)
	// Reading for long counts as well.
	f, err := b.File(s.Token, "index.m3u8", func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b.clk.Advance(5 * time.Hour)
	if _, err := f.Read(make([]byte, 1)); err != nil {
		t.Error(err)
	}
	b.clk.Advance(6*time.Hour - time.Second)
	b.expect(s, map[string]string{"index.m3u8": over})
	// But not for more than a day.
	b.clk.Advance(time.Hour + 3*time.Second)
	b.expect(s, map[string]string{"index.m3u8": "not found"})
	if _, err := f.Read(make([]byte, 1)); err == nil {
		t.Error("it's read after its end")
	}

	s = b.create("")
	b.clk.Advance(6 * time.Hour)
	b.expect(s, map[string]string{"index.m3u8": "not found"})
	if b.RunsPlayed("r1") {
		t.Error("it's watched after its end")
	}
}

// Once a recording is finished, a player that stopped asking doesn't keep its
// runs: they are the recording a second time.
func TestRunsPlayed(t *testing.T) {
	b := newBench(t)
	b.write("runs/live.m3u8", over)
	b.write("runs/001/seg-00000.m4s", "media")
	s := b.create("")
	b.clk.Advance(runsIdle - time.Second)
	if !b.RunsPlayed("r1") {
		t.Error("they are released while they are played")
	}
	b.expect(s, map[string]string{"index.m3u8": over})
	b.clk.Advance(runsIdle - time.Second)
	if !b.RunsPlayed("r1") {
		t.Error("asking for the playlist counts")
	}
	// Reading counts, and an open file without reading doesn't.
	stopped := false
	f, err := b.File(s.Token, "001/seg-00000.m4s", func() { stopped = true })
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b.clk.Advance(runsIdle - time.Second)
	if _, err := f.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	b.clk.Advance(runsIdle - time.Second)
	if !b.RunsPlayed("r1") {
		t.Error("reading doesn't count")
	}
	b.clk.Advance(time.Second)
	if b.RunsPlayed("r1") {
		t.Error("an idle player keeps them")
	}
	if _, err := f.Read(make([]byte, 1)); err == nil || !stopped {
		t.Error("the file is still sent")
	}
	b.expect(s, map[string]string{"index.m3u8": "not found"})
}

// Asking for what isn't there doesn't keep the runs, and each player keeps
// them only for itself.
func TestRunsPlayedBy(t *testing.T) {
	b := newBench(t)
	b.write("runs/live.m3u8", over)
	b.write("runs/001/seg-00000.m4s", "media")
	broken, playing := b.create(""), b.create("")
	for range 3 {
		b.clk.Advance(runsIdle - time.Second)
		b.expect(broken, map[string]string{"001/seg-00009.m4s": "not found"})
		b.expect(playing, map[string]string{"001/seg-00000.m4s": "media"})
		if !b.RunsPlayed("r1") {
			t.Fatal("they are released while they are played")
		}
	}
	b.expect(broken, map[string]string{"index.m3u8": "not found"})
	b.expect(playing, map[string]string{"index.m3u8": over})
	b.clk.Advance(runsIdle)
	if b.RunsPlayed("r1") {
		t.Error("an idle player keeps them")
	}
}

// Somebody who asks just as the runs are let go gets the files.
func TestCreatedWhileReleased(t *testing.T) {
	b := newBench(t)
	b.write("runs/live.m3u8", over)
	once := false
	b.Sessions.root = func() string {
		if !once {
			once = true
			b.write("index.m3u8", "index")
			b.clk.Advance(runsIdle)
			if b.RunsPlayed("r1") {
				t.Error("nobody plays them yet")
			}
		}
		return b.root
	}
	s := b.create("")
	b.expect(s, map[string]string{"index.m3u8": "index"})
}

func TestEnd(t *testing.T) {
	b := newBench(t)
	b.write("index.m3u8", "index")
	admin, one, two := b.create(""), b.create("one"), b.create("two")
	if b.RunsPlayed("r1") {
		t.Error("who plays the files doesn't need the runs")
	}
	stopped := false
	f, err := b.File(one.Token, "index.m3u8", func() { stopped = true })
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b.EndDevice("one")
	if _, err := io.ReadAll(f); !errors.Is(err, ErrNotFound) {
		t.Errorf("a revoked device reads on: %v", err)
	}
	if _, err := f.f.Stat(); !errors.Is(err, os.ErrClosed) || !stopped {
		t.Errorf("its file is still open: %v, %v", err, stopped)
	}
	b.expect(one, map[string]string{"index.m3u8": "not found"})
	// Its last request may have been let in before.
	if _, err := b.Create(Recording{"r1", dir}, "one"); !errors.Is(err, ErrRevoked) {
		t.Errorf("a revoked device gets a session: %v", err)
	}
	b.expect(two, map[string]string{"index.m3u8": "index"})
	b.End("r2")
	b.expect(admin, map[string]string{"index.m3u8": "index"})
	b.End("r1")
	// The database may still have it.
	if _, err := b.Create(Recording{"r1", dir}, ""); !errors.Is(err, ErrNoMedia) {
		t.Errorf("a deleted recording gets a session: %v", err)
	}
	b.expect(two, map[string]string{"index.m3u8": "not found"})
	b.expect(admin, map[string]string{"index.m3u8": "not found"})
}

func TestTooMany(t *testing.T) {
	b := newBench(t)
	b.write("index.m3u8", "index")
	for range MaxSessions {
		b.create("")
	}
	if _, err := b.Create(Recording{"r1", dir}, ""); !errors.Is(err, ErrTooMany) {
		t.Error(err)
	}
	b.clk.Advance(6 * time.Hour)
	b.create("")
	if n := len(b.sessions); n != 1 {
		t.Errorf("%d sessions are kept", n)
	}
}

// A session that ends while it's made isn't handed out.
func TestEndsWhileCreating(t *testing.T) {
	b := newBench(t)
	b.write("index.m3u8", "index")
	for want, end := range map[error]func(){ErrRevoked: func() { b.EndDevice("one") }, ErrNoMedia: func() { b.End("r1") }} {
		device := "two"
		if want == ErrRevoked {
			device = "one"
		}
		b.Sessions.root = func() string { end(); return b.root }
		if s, err := b.Create(Recording{"r1", dir}, device); err != want {
			t.Errorf("%+v, %v, want %v", s, err, want)
		}
		b.Sessions = New(func() string { return b.root }, b.clk)
	}
}
