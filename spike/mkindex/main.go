// mkindex writes a VOD HLS playlist with byte ranges over fragmented MP4 files.
// Usage: mkindex part1.mp4 [part2.mp4 ...] > index.m3u8   (files must be in the playlist's folder)
package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

type box struct {
	typ       string
	off, size int64
}

func boxes(r io.ReaderAt, start, end int64) ([]box, error) {
	var out []box
	for off := start; off < end; {
		var h [16]byte
		if _, err := r.ReadAt(h[:8], off); err != nil {
			return nil, err
		}
		size, hdr := int64(binary.BigEndian.Uint32(h[:4])), int64(8)
		if size == 1 {
			if _, err := r.ReadAt(h[8:16], off+8); err != nil {
				return nil, err
			}
			size, hdr = int64(binary.BigEndian.Uint64(h[8:16])), 16
		}
		if size == 0 {
			size = end - off
		}
		if size < hdr || off+size > end {
			return nil, fmt.Errorf("bad box at %d", off)
		}
		out = append(out, box{string(h[4:8]), off, size})
		off += size
	}
	return out, nil
}

func payload(r io.ReaderAt, b box) []byte {
	p := make([]byte, b.size-8)
	if _, err := r.ReadAt(p, b.off+8); err != nil {
		panic(err)
	}
	return p
}

func kids(r io.ReaderAt, b box) []box {
	bs, err := boxes(r, b.off+8, b.off+b.size)
	if err != nil {
		panic(err)
	}
	return bs
}

func find(bs []box, typ string) (box, bool) {
	for _, b := range bs {
		if b.typ == typ {
			return b, true
		}
	}
	return box{}, false
}

// videoTrack returns the track ID and timescale of the first video track in moov.
func videoTrack(r io.ReaderAt, moov box) (uint32, uint32) {
	for _, trak := range kids(r, moov) {
		if trak.typ != "trak" {
			continue
		}
		tk := kids(r, trak)
		tkhd, _ := find(tk, "tkhd")
		mdia, _ := find(tk, "mdia")
		mk := kids(r, mdia)
		hdlr, _ := find(mk, "hdlr")
		if string(payload(r, hdlr)[8:12]) != "vide" {
			continue
		}
		th, md := payload(r, tkhd), payload(r, func() box { b, _ := find(mk, "mdhd"); return b }())
		id := binary.BigEndian.Uint32(th[12:16])
		if th[0] == 1 {
			id = binary.BigEndian.Uint32(th[20:24])
		}
		ts := binary.BigEndian.Uint32(md[12:16])
		if md[0] == 1 {
			ts = binary.BigEndian.Uint32(md[20:24])
		}
		return id, ts
	}
	panic("no video track")
}

// baseTime returns the tfdt of the given track in a moof.
func baseTime(r io.ReaderAt, moof box, track uint32) uint64 {
	for _, traf := range kids(r, moof) {
		if traf.typ != "traf" {
			continue
		}
		tk := kids(r, traf)
		tfhd, _ := find(tk, "tfhd")
		if binary.BigEndian.Uint32(payload(r, tfhd)[4:8]) != track {
			continue
		}
		tfdt, _ := find(tk, "tfdt")
		p := payload(r, tfdt)
		if p[0] == 1 {
			return binary.BigEndian.Uint64(p[4:12])
		}
		return uint64(binary.BigEndian.Uint32(p[4:8]))
	}
	panic("track not in moof")
}

func duration(path string) float64 {
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", path).Output()
	if err != nil {
		panic(err)
	}
	d, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil {
		panic(err)
	}
	return d
}

type seg struct {
	off, size int64
	dur       float64
}

func main() {
	var body strings.Builder
	maxDur := 0.0
	for i, path := range os.Args[1:] {
		f, err := os.Open(path)
		if err != nil {
			panic(err)
		}
		fi, _ := f.Stat()
		top, err := boxes(f, 0, fi.Size())
		if err != nil {
			panic(err)
		}
		moov, _ := find(top, "moov")
		track, scale := videoTrack(f, moov)
		var starts []float64
		var frags []seg
		for j, b := range top {
			if b.typ != "moof" || j+1 >= len(top) || top[j+1].typ != "mdat" {
				continue
			}
			starts = append(starts, float64(baseTime(f, b, track))/float64(scale))
			frags = append(frags, seg{b.off, b.size + top[j+1].size, 0})
		}
		end := starts[0] + duration(path)
		var segs []seg
		for j := 0; j < len(frags); {
			s := seg{off: frags[j].off}
			k := j
			for k < len(frags) && (k == j || starts[k]-starts[j] < 6) {
				s.size = frags[k].off + frags[k].size - s.off
				k++
			}
			next := end
			if k < len(frags) {
				next = starts[k]
			}
			s.dur = next - starts[j]
			segs = append(segs, s)
			j = k
		}
		name := filepath.Base(path)
		if i > 0 {
			body.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		fmt.Fprintf(&body, "#EXT-X-MAP:URI=%q,BYTERANGE=\"%d@0\"\n", name, moov.off+moov.size)
		for _, s := range segs {
			maxDur = math.Max(maxDur, s.dur)
			fmt.Fprintf(&body, "#EXTINF:%.3f,\n#EXT-X-BYTERANGE:%d@%d\n%s\n", s.dur, s.size, s.off, name)
		}
		f.Close()
	}
	fmt.Printf("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-INDEPENDENT-SEGMENTS\n%s#EXT-X-ENDLIST\n",
		int(math.Ceil(maxDur)), body.String())
}
