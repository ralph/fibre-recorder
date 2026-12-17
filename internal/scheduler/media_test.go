package scheduler

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"fibre-recorder/internal/auth"
	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/config"
	"fibre-recorder/internal/events"
	"fibre-recorder/internal/ffmpeg"
	"fibre-recorder/internal/finalize"
	"fibre-recorder/internal/fsutil"
	"fibre-recorder/internal/library"
	"fibre-recorder/internal/playback"
	"fibre-recorder/internal/recorder"
	"fibre-recorder/internal/store"
	"fibre-recorder/internal/testutil/streams"
)

// From a playlist's URL to an MP4, with everything real. In the middle, the
// server restarts.
func TestRecordsForReal(t *testing.T) {
	t.Parallel()
	streams.NeedFFmpeg(t)
	tools, err := ffmpeg.Find(clock.Real{})
	if err != nil {
		t.Fatal(err)
	}
	ts := streams.Media{Length: 20 * time.Second}.TS(t)
	srv := streams.NewServer(t)
	srv.Handle("/ch1", &streams.Relay{Data: ts, Chunk: len(ts) / 100, Interval: 200 * time.Millisecond})
	srv.Handle("/list.m3u", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "#EXTM3U\n#EXTINF:-1,One\n"+srv.URL("/ch1")+"\n")
	}))

	dir := t.TempDir()
	st, err := store.Open(t.Context(), filepath.Join(dir, "fr.db"), filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := config.Defaults("linux", "")
	cfg.Paths.Recordings = dir
	cfg.Recording.DiskReserve = 0
	log := slog.New(slog.NewTextHandler(t.Output(), nil))
	lib := library.New(st.DB(), clock.Real{}, srv.Client(), func() *config.Config { return &cfg }, log)
	name, list := "List", srv.URL("/list.m3u")
	p, _, err := lib.Add(t.Context(), auth.Admin, library.Input{Name: &name, URL: &list})
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.RefreshPlaylist(t.Context(), p.ID); err != nil {
		t.Fatal(err)
	}
	channels, err := lib.Channels(t.Context(), auth.Admin, "", "", 1)
	if err != nil || len(channels) != 1 {
		t.Fatal(channels, err)
	}

	ev, err := events.Open(t.Context(), events.Options{Dir: filepath.Join(dir, "events")})
	if err != nil {
		t.Fatal(err)
	}
	defer ev.Close()
	start := func() (*Scheduler, func()) {
		ctx, cancel := context.WithCancel(t.Context())
		stream := events.NewWriter(ev)
		s := New(Options{DB: st.DB(), Stream: stream, People: idsAreNames{}, Clock: clock.Real{}, Log: log, Config: func() *config.Config { return &cfg }, Library: lib, Fetch: srv.Client(), Runner: tools, Free: fsutil.Free,
			Finalize: finalize.New(finalize.Options{Tools: tools, Clock: clock.Real{}, Log: log, Free: fsutil.Free, Reserve: func() int64 { return 0 }}),
			Viewers:  playback.New(func() string { return dir }, clock.Real{})})
		if err := stream.Start(t.Context()); err != nil { // beyond Run: its jobs write as they stop
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { defer close(done); s.Run(ctx) }()
		return s, func() { cancel(); <-done }
	}
	s, stop := start()
	r, _, err := s.Create(t.Context(), auth.Admin, Request{ChannelID: channels[0].ID, Now: true, End: time.Now().Add(14 * time.Second), Title: "Was?"}, "")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Second)
	stop()
	s, stop = start()
	defer stop()

	var history []Event
	for deadline := time.Now().Add(40 * time.Second); r.State != StateDone; time.Sleep(50 * time.Millisecond) {
		if r, history, err = s.Get(t.Context(), auth.Admin, r.ID); err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("it's still %+v", r)
		}
	}
	var kinds []recorder.EventKind
	for _, e := range history {
		kinds = append(kinds, e.Kind)
	}
	if r.Status() != StatusCompleted || !r.PlaybackAvailable() || !r.ApplePlayable || r.Duration < 9*time.Second || len(r.Parts) != 1 || len(r.Tracks) != 2 {
		t.Errorf("%+v", r)
	}
	if !slices.Contains(kinds, recorder.Started) || kinds[len(kinds)-1] != EventFinished {
		t.Errorf("events %v", kinds)
	}
	folder := filepath.Join(dir, r.Dir)
	if f := folderFiles(folder); strings.Contains(f, "runs") || !strings.Contains(f, finalize.ThumbnailFile) {
		t.Errorf("files: %s", f)
	}
	media, err := os.ReadFile(filepath.Join(folder, r.Parts[0].File))
	if err != nil {
		t.Fatal(err)
	}
	if n, want := streams.Frames(t, media), r.Duration.Seconds()*25; float64(n) < want*0.8 || float64(n) > want*1.1 {
		t.Errorf("%d frames in %v", n, r.Duration)
	}
}
