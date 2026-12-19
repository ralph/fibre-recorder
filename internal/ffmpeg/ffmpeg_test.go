package ffmpeg

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/clock"
	"github.com/ralph/fibre-recorder/internal/testutil/streams"
)

func tools(t *testing.T) *Tools {
	t.Helper()
	streams.NeedFFmpeg(t)
	tools, err := Find(clock.Real{})
	if err != nil {
		t.Fatal(err)
	}
	return tools
}

func probe(t *testing.T, tools *Tools, f Format, data []byte) []Stream {
	t.Helper()
	s, err := tools.Probe(f, data[:len(data)/2], data[len(data)/2:])
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// record runs data through a process and returns the result in one piece.
func record(t *testing.T, tools *Tools, data []byte) ([]byte, []Segment, []Track) {
	t.Helper()
	dir := t.TempDir()
	segments, tracks := recordTo(t, tools, dir, data)
	out, err := os.ReadFile(filepath.Join(dir, InitFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range segments {
		b, err := os.ReadFile(filepath.Join(dir, s.Name))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, b...)
	}
	return out, segments, tracks
}

// recordTo runs MPEG-TS through a process that writes to dir.
func recordTo(t *testing.T, tools *Tools, dir string, data []byte) ([]Segment, []Track) {
	t.Helper()
	tracks, _, err := Tracks(probe(t, tools, TS, data), nil)
	if err != nil {
		t.Fatal(err)
	}
	p, err := tools.Start(dir, tracks)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Finish()
	for part := range slices.Chunk(data, 100_000) {
		if err := p.Write(part); err != nil {
			t.Fatal(err)
		}
	}
	p.Finish()
	<-p.Done()
	if err := p.Err(); err != nil {
		t.Fatal(err)
	}
	segments, err := p.Segments()
	if err != nil {
		t.Fatal(err)
	}
	// What it knows it keeps, even if the disk goes away.
	list := filepath.Join(dir, listFile)
	if err := os.Rename(list, list+"-away"); err != nil {
		t.Fatal(err)
	}
	if again, err := p.Segments(); err == nil || len(again) != len(segments) {
		t.Errorf("without the list: %d segments, %v", len(again), err)
	}
	if err := os.Rename(list+"-away", list); err != nil {
		t.Fatal(err)
	}
	return segments, tracks
}

func total(s []Segment) (d time.Duration) {
	for _, s := range s {
		d += s.Duration
	}
	return d
}

func TestRecord(t *testing.T) {
	tools := tools(t)
	for name, c := range map[string]struct {
		media streams.Media
		want  string // codec, tag, width or channels per track
		plays bool
	}{
		"H.264, AAC":    {streams.Media{}, "h264 avc1 320, aac mp4a 2", true},
		"HEVC, E-AC-3":  {streams.Media{Video: "libx265", Audio: "eac3", Channels: 6}, "hevc hvc1 320, eac3 ec-3 6", true},
		"H.264, AC-3":   {streams.Media{Audio: "ac3"}, "h264 avc1 320, ac3 ac-3 2", true},
		"MPEG-2, MP2":   {streams.Media{Video: "mpeg2video", Audio: "mp2"}, "mpeg2video mp4v 320, aac mp4a 2", false},
		"radio":         {streams.Media{Video: "none", Audio: "mp2"}, "aac mp4a 2", true},
		"without sound": {streams.Media{Audio: "none"}, "h264 avc1 320", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c.media.Length = 14 * time.Second
			out, segments, tracks := record(t, tools, c.media.TS(t))
			if len(segments) != 3 || segments[0].Duration.Round(time.Second) != 6*time.Second || total(segments).Round(time.Second) != 14*time.Second {
				t.Errorf("segments %v", segments)
			}
			var got []string
			for _, line := range strings.Split(strings.TrimSpace(streams.FFprobe(t, out, "-show_entries", "stream=codec_name,codec_tag_string,width,channels", "-of", "compact=p=0:nk=1")), "\n") {
				got = append(got, strings.TrimSuffix(strings.ReplaceAll(line, "|", " "), " "))
			}
			if g := strings.Join(got, ", "); g != c.want {
				t.Errorf("recorded %q, want %q", g, c.want)
			}
			if ApplePlays(tracks[0].Type, tracks[0].Codec) != c.plays {
				t.Errorf("playable: %v", !c.plays)
			}
		})
	}
}

func TestProbe(t *testing.T) {
	tools := tools(t)
	ts := streams.Media{Length: 2 * time.Second}.TS(t)
	got := probe(t, tools, TS, ts)
	if len(got) != 2 {
		t.Fatalf("streams %+v", got)
	}
	v, a := got[0], got[1]
	if v.ID != 0x100 || v.Type != "video" || v.Codec != "h264" || v.Width != 320 || v.Height != 180 || v.Config == "" || v.Profile == "" {
		t.Errorf("video %+v", v)
	}
	if a.ID != 0x101 || a.Type != "audio" || a.Codec != "aac" || a.SampleRate != 48000 || a.Channels != 2 {
		t.Errorf("audio %+v", a)
	}
	if _, err := tools.Probe(MP4, []byte("not a movie")); !errors.Is(err, ErrNoMedia) {
		t.Errorf("junk: %v", err)
	}
	if _, err := (&Tools{ffprobe: "/none"}).Probe(MP4, nil); err == nil || errors.Is(err, ErrNoMedia) {
		t.Errorf("a missing program: %v", err)
	}
}

func TestTracks(t *testing.T) {
	v := func(index, w int) Stream {
		return Stream{Index: index, ID: 0x100 + index, Type: "video", Codec: "h264", Width: w, Height: w / 2}
	}
	a := func(index int, codec string) Stream {
		return Stream{Index: index, ID: 0x100 + index, Type: "audio", Codec: codec, SampleRate: 48000, Channels: 2}
	}
	cover := v(0, 4000)
	cover.Cover = true
	silent := a(2, "ac3")
	silent.Channels = 0
	for name, c := range map[string]struct {
		streams   []Stream
		programme []int
		tracks    string
		skipped   string
	}{
		"highest resolution": {[]Stream{v(0, 720), v(1, 1920), v(2, 1920)}, nil, "1", "0 another video, 2 another video"},
		"a cover isn't":      {[]Stream{cover, a(1, "aac")}, nil, "1", "0 another video"},
		"conversion":         {[]Stream{v(0, 720), a(1, "mp2"), a(2, "eac3"), a(3, "aac_latm")}, nil, "0 1* 2 3*", ""},
		"silent track":       {[]Stream{v(0, 720), a(1, "aac"), silent}, nil, "0 1", "2 nothing in it"},
		"subtitles":          {[]Stream{v(0, 720), {Index: 1, Type: "subtitle"}, {Index: 2, Type: "data"}}, nil, "0", "1 not recorded, 2 not recorded"},
		"programme":          {[]Stream{v(0, 1920), v(1, 720), a(2, "aac"), a(3, "aac")}, []int{0x101, 0x103}, "1 3", "0 other programme, 2 other programme"},
	} {
		tracks, skipped, err := Tracks(c.streams, c.programme)
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
		var got, left []string
		for _, tr := range tracks {
			s := strconv.Itoa(tr.Index)
			if tr.Convert {
				s += "*"
			}
			got = append(got, s)
		}
		for _, s := range skipped {
			left = append(left, fmt.Sprintf("%d %s", s.Index, s.Why))
		}
		if g, l := strings.Join(got, " "), strings.Join(left, ", "); g != c.tracks || l != c.skipped {
			t.Errorf("%s: %q, skipped %q", name, g, l)
		}
	}
}

func TestNothingToRecord(t *testing.T) {
	a := Stream{Index: 1, Type: "audio", Codec: "aac", SampleRate: 48000, Channels: 2}
	for name, s := range map[string][]Stream{
		"nothing":         nil,
		"subtitles":       {{Type: "subtitle"}},
		"video not clear": {{Type: "video", Codec: "h264"}, a},
	} {
		if _, _, err := Tracks(s, nil); !errors.Is(err, ErrNoMedia) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestConvertedAudioBitrate(t *testing.T) {
	a := strings.Join(args([]Track{
		{Stream: Stream{Type: "audio", Codec: "mp2", Channels: 1}, Convert: true},
		{Stream: Stream{Type: "audio", Codec: "aac", Channels: 2}},
		{Stream: Stream{Type: "audio", Codec: "dts", Channels: 6}, Convert: true},
	}), " ")
	if want := "-c:a:0 aac -b:a:0 128k -bsf:a:1 aac_adtstoasc -c:a:2 aac -b:a:2 384k"; !strings.Contains(a, want) {
		t.Errorf("args %s", a)
	}
}

// script is a stand-in for ffmpeg.
func script(t *testing.T, c clock.Clock, body string) *Tools {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	return &Tools{ffmpeg: path, env: []string{"PATH=" + os.Getenv("PATH")}, clock: c}
}

func wait(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timeout: %s", what)
		}
	}
}

// A process that ignores the end of its input is asked to stop, then killed
// along with its children.
func TestStopsWhateverHappens(t *testing.T) {
	c := clock.NewFake(time.Unix(0, 0))
	dir := t.TempDir()
	p, err := script(t, c, `trap 'echo terminated >&2; touch term' TERM; touch up; while :; do sleep 0.05; done`).Start(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	exists := func(name string) func() bool {
		return func() bool { _, err := os.Stat(filepath.Join(dir, name)); return err == nil }
	}
	wait(t, "started", exists("up"))
	p.Finish()
	p.Finish()
	wait(t, "waiting for its exit", func() bool { return c.Waiters() == 1 })
	c.Advance(finishTime - time.Second)
	time.Sleep(50 * time.Millisecond)
	if exists("term")() {
		t.Error("asked to stop too early")
	}
	c.Advance(time.Second)
	wait(t, "SIGTERM", exists("term"))
	wait(t, "waiting again", func() bool { return c.Waiters() == 1 })
	select {
	case <-p.Done():
		t.Fatal("gone already")
	default:
	}
	c.Advance(killTime)
	<-p.Done()
	if err := p.Err(); err == nil || !strings.Contains(err.Error(), "terminated") {
		t.Errorf("error %v", err)
	}
}

func TestExitsOnItsOwn(t *testing.T) {
	for _, body := range []string{"echo broken >&2; exit 1", "exit 0"} {
		p, err := script(t, clock.Real{}, body).Start(t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		<-p.Done()
		if p.Err() == nil {
			t.Errorf("%q: no error", body)
		}
		p.Write([]byte("x")) // must not block or panic
		p.Finish()
	}
}

func TestSlow(t *testing.T) {
	c := clock.NewFake(time.Unix(0, 0))
	p, err := script(t, c, "exec sleep 60").Start(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	big := bytes.Repeat([]byte("x"), maxQueue/2)
	errs := make(chan error, 1)
	go func() {
		for {
			if err := p.Write(big); err != nil {
				errs <- err
				return
			}
		}
	}()
	var got error
	wait(t, "giving up", func() bool {
		c.Advance(time.Second)
		select {
		case got = <-errs:
			return true
		default:
			return false
		}
	})
	if !errors.Is(got, ErrSlow) {
		t.Errorf("error %v", got)
	}
	p.Finish()
	wait(t, "the first step", func() bool { return c.Waiters() > 0 })
	c.Advance(finishTime)
	<-p.Done()
}

// What waits for a process that is gone would stay in memory for as long as
// the recording runs.
func TestQueueLetsGo(t *testing.T) {
	q := &queue{wake: make(chan struct{}, 1), room: make(chan struct{}, 1)}
	for range 4 {
		q.add(make([]byte, maxQueue/4))
	}
	if q.add([]byte("x")) {
		t.Error("takes more than it should")
	}
	r, w := io.Pipe()
	exited := make(chan struct{})
	go func() { q.copyTo(w, nil); close(exited) }()
	io.ReadFull(r, make([]byte, maxQueue/8))
	if q.add([]byte("x")) {
		t.Error("half a part is out, and it counts as a whole one")
	}
	r.Close()
	<-exited
	if q.parts != nil || q.size != 0 || !q.add([]byte("x")) || q.parts != nil {
		t.Errorf("%d parts, %d bytes", len(q.parts), q.size)
	}
}

func TestTail(t *testing.T) {
	var b tail
	for i := range 10_000 {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	if s := b.String(); len(s) > maxTail || !strings.HasSuffix(s, "line 9999") {
		t.Errorf("%d bytes, ends %q", len(s), s[len(s)-20:])
	}
}

func TestVersion(t *testing.T) {
	for out, want := range map[string]string{
		"ffmpeg version 7.1.6-0+deb13u1 Copyright (c) 2000-2026": "[7 1 6] true",
		"ffmpeg version 9.1 Copyright":                           "[9 1 0] true",
		"ffmpeg version n8.0.1 Copyright":                        "[8 0 1] true",
		"ffmpeg version N-121000-gabcdef Copyright":              "[0 0 0] false",
	} {
		if v, ok := version([]byte(out)); fmt.Sprint(v, ok) != want {
			t.Errorf("%q: %v %v", out, v, ok)
		}
	}
	for _, old := range []string{"ffmpeg version 8.0.1-1ubuntu1", "ffmpeg version 7.1.6-0+deb13u1"} {
		if v, _ := version([]byte(old)); slices.Compare(v[:], MinVersion[:]) >= 0 {
			t.Errorf("%s is new enough", old)
		}
	}
}
