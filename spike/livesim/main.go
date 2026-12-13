// livesim -rec spike/out/rec/r2 -dst spike/out/live/r2
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type entry struct {
	run, uri string
	dur      float64
}

func main() {
	rec := flag.String("rec", "", "recording folder with runs/NNN/run.m3u8")
	dst := flag.String("dst", "", "output folder")
	flag.Parse()
	runs, _ := filepath.Glob(filepath.Join(*rec, "runs", "*", "run.m3u8"))
	if err := os.MkdirAll(*dst, 0o755); err != nil {
		panic(err)
	}
	var lines []string
	publish := func(end bool) {
		text := "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:7\n#EXT-X-PLAYLIST-TYPE:EVENT\n" + strings.Join(lines, "")
		if end {
			text += "#EXT-X-ENDLIST\n"
		}
		tmp := filepath.Join(*dst, "live.m3u8.tmp")
		if err := os.WriteFile(tmp, []byte(text), 0o644); err != nil {
			panic(err)
		}
		if err := os.Rename(tmp, filepath.Join(*dst, "live.m3u8")); err != nil {
			panic(err)
		}
	}
	for i, pl := range runs {
		run := filepath.Base(filepath.Dir(pl))
		if err := os.MkdirAll(filepath.Join(*dst, run), 0o755); err != nil {
			panic(err)
		}
		link(filepath.Join(filepath.Dir(pl), "init.mp4"), filepath.Join(*dst, run, "init.mp4"))
		if i > 0 {
			lines = append(lines, "#EXT-X-DISCONTINUITY\n")
		}
		lines = append(lines, fmt.Sprintf("#EXT-X-MAP:URI=\"%s/init.mp4\"\n", run))
		for _, e := range read(pl, run) {
			link(filepath.Join(filepath.Dir(pl), e.uri), filepath.Join(*dst, run, e.uri))
			lines = append(lines, fmt.Sprintf("#EXTINF:%.3f,\n%s/%s\n", e.dur, run, e.uri))
			publish(false)
			fmt.Println("published", run, e.uri)
			time.Sleep(time.Duration(e.dur * float64(time.Second)))
		}
	}
	publish(true)
	fmt.Println("ENDLIST")
}

func read(path, run string) []entry {
	f, err := os.Open(path)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	var out []entry
	var dur float64
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		l := sc.Text()
		switch {
		case strings.HasPrefix(l, "#EXTINF:"):
			dur, _ = strconv.ParseFloat(strings.TrimSuffix(strings.TrimPrefix(l, "#EXTINF:"), ","), 64)
		case l != "" && !strings.HasPrefix(l, "#"):
			out = append(out, entry{run, l, dur})
		}
	}
	return out
}

func link(src, dst string) {
	_ = os.Remove(dst)
	if err := os.Link(src, dst); err != nil {
		panic(err)
	}
}
