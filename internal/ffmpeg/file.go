package ffmpeg

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// run runs a program to its end in dir ("": ours) and returns what it
// writes to stdout. It's killed if ctx ends.
func (t *Tools) run(ctx context.Context, path, dir string, stdin io.Reader, args ...string) ([]byte, error) {
	cmd, stderr := t.command(ctx, path, dir, stdin, args...)
	out, err := cmd.Output()
	if err != nil {
		return nil, failed(ctx, path, err, stderr)
	}
	return out, nil
}

// command is a program that runs to its end, in its own process group as in
// Start, and is killed with it if ctx ends.
func (t *Tools) command(ctx context.Context, path, dir string, stdin io.Reader, args ...string) (*exec.Cmd, *tail) {
	stderr := new(tail)
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir, cmd.Env, cmd.Stdin, cmd.Stderr = dir, t.env, stdin, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = waitDelay // stdin may be stuck on a slow disk
	return cmd, stderr
}

const waitDelay = 10 * time.Second

// failed tells why a command ended badly: ctx's end, or its own.
func failed(ctx context.Context, path string, err error, stderr *tail) error {
	return fmt.Errorf("%s: %w: %s", filepath.Base(path), cmp.Or(context.Cause(ctx), err), stderr)
}

// Run is the media of a run.
type Run struct {
	// Dir is the folder of the init section and the segments, relative to
	// the one Join works in.
	Dir      string
	Segments []Segment
	// Length is how long its longest track is. The next run starts after
	// that. The segments only tell how long the picture is.
	Length time.Duration
}

// Join writes the media of several runs to the MP4 file out, one after the
// other. All must have the same format, and video says whether they have a
// picture. dir is a folder for this call's own files. ffmpeg leaves out
// segments it can't read without calling that an error: compare the samples.
//
// The file is fragmented, with a fragment per keyframe, and with an index at
// its end. AVPlayer can play it by byte ranges and VLC can seek in it (M0).
func (t *Tools) Join(ctx context.Context, dir string, runs []Run, video bool, out string) error {
	// ffmpeg reads each run as an HLS playlist. With its own list of files
	// (concatf) it would open all of them at once, which are thousands.
	list := "ffconcat version 1.0\n"
	for i, r := range runs {
		name := fmt.Sprintf("run%d.m3u8", i+1)
		b, err := playlist(r)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			return err
		}
		list += fmt.Sprintf("file 'file:%s'\nduration %.6f\n", name, r.Length.Seconds())
	}
	if err := os.WriteFile(filepath.Join(dir, "runs.txt"), []byte(list), 0o600); err != nil {
		return err
	}
	_, err := t.run(ctx, t.ffmpeg, dir, nil, joinArgs("runs.txt", video, out)...)
	return err
}

func playlist(r Run) ([]byte, error) {
	var b strings.Builder
	target := 1
	for _, s := range r.Segments {
		target = max(target, int(s.Duration.Seconds()+1))
		if strings.ContainsAny(r.Dir+s.Name, "\r\n\"#?%:") {
			return nil, fmt.Errorf("%q in %q doesn't work in a playlist", s.Name, r.Dir)
		}
	}
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-MAP:URI=\"%s/%s\"\n", target, r.Dir, InitFile)
	for _, s := range r.Segments {
		fmt.Fprintf(&b, "#EXTINF:%.6f,\n%s/%s\n", s.Duration.Seconds(), r.Dir, s.Name)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return []byte(b.String()), nil
}

func joinArgs(list string, video bool, out string) []string {
	a := []string{"-hide_banner", "-loglevel", "warning", "-nostdin", "-nostats", "-y",
		"-protocol_whitelist", "file", "-f", "concat", "-safe", "0", "-i", list, "-map", "0", "-c", "copy"}
	// delay_moov: AC-3 and E-AC-3 need a look at the first packets before
	// the header can be written.
	flags := "+empty_moov+default_base_moof+delay_moov"
	if video {
		// Not one per picture if each is a keyframe.
		flags += "+frag_keyframe"
		a = append(a, "-min_frag_duration", "900000")
	} else {
		a = append(a, "-frag_duration", "2000000")
	}
	return append(a, "-movflags", flags, "-use_editlist", "0", "-f", "mp4", out) // see args
}

// Thumbnail writes a picture of a file made by Join as a JPEG file, 640
// pixels wide: the keyframe at or before a time.
func (t *Tools) Thumbnail(ctx context.Context, video string, at time.Duration, out string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	_, err := t.run(ctx, t.ffmpeg, "", nil, "-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-protocol_whitelist", "file",
		// With its index at the end, ffmpeg doesn't have to look for each
		// fragment first, which are thousands.
		"-use_mfra_for", "pts", "-noaccurate_seek",
		"-ss", strconv.FormatFloat(at.Seconds(), 'f', 3, 64), "-i", "file:"+video, "-map", "0:v:0", "-frames:v", "1",
		// Old SD channels don't have square pixels.
		"-vf", "yadif=deint=interlaced,scale=640:'2*trunc(320/dar)',setsar=1", "-q:v", "4", "-f", "image2", "-update", "1", "file:"+out)
	if err != nil {
		return err
	}
	if fi, err := os.Stat(out); err != nil || fi.Size() == 0 {
		return errors.New("ffmpeg made no picture")
	}
	return nil
}
