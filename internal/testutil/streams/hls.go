package streams

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Segment is one segment of a live HLS playlist.
type Segment struct {
	Data          []byte
	Init          []byte // fMP4
	Duration      time.Duration
	Time          time.Time // EXT-X-PROGRAM-DATE-TIME
	Discontinuity bool
	Gap           bool // announced as missing (EXT-X-GAP)
	Encrypted     bool
}

// Playlist is a live media playlist: a window that moves over Segments as
// they are published. Each time it's loaded it publishes PerLoad more, so a
// test advances exactly as fast as the client under test.
type Playlist struct {
	Segments []Segment
	First    int64 // the media sequence number of Segments[0]
	Window   int   // segments listed at once; 0: all published ones
	PerLoad  int
	// ByteRange puts all media into one file.
	ByteRange bool
	// Endless leaves the playlist without EXT-X-ENDLIST once all segments
	// are published.
	Endless bool

	mu        sync.Mutex
	published int
	url       string
}

// Publish adds n segments to the playlist.
func (p *Playlist) Publish(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.published = min(p.published+n, len(p.Segments))
}

// Renumber changes the sequence numbers, like a packager that restarted.
func (p *Playlist) Renumber(first int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.First = first
}

// AddHLS serves a playlist at /name.m3u8 with its segments below /name/.
func (s *Server) AddHLS(name string, p *Playlist) {
	p.url = "/" + name
	s.Handle(p.url+".m3u8", http.HandlerFunc(p.serveList))
	for i, seg := range p.Segments {
		s.Handle(fmt.Sprintf("%s/%d.seg", p.url, i), serveBytes(seg.Data))
		s.Handle(fmt.Sprintf("%s/%d.init", p.url, i), serveBytes(seg.Init))
	}
	var all []byte
	for _, seg := range p.Segments {
		all = append(append(all, seg.Init...), seg.Data...)
	}
	s.Handle(p.url+"/all", serveBytes(all))
}

func serveBytes(b []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
	})
}

func (p *Playlist) serveList(w http.ResponseWriter, _ *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	fmt.Fprint(w, p.text())
	p.published = min(p.published+p.PerLoad, len(p.Segments))
}

func (p *Playlist) text() string {
	from := 0
	if p.Window > 0 {
		from = max(0, p.published-p.Window)
	}
	target := time.Second
	for _, s := range p.Segments {
		target = max(target, s.Duration)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:%d\n", (target+time.Second-1)/time.Second, p.First+int64(from))
	removed := 0
	for _, s := range p.Segments[:from] {
		if s.Discontinuity {
			removed++
		}
	}
	fmt.Fprintf(&b, "#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", removed)
	offset, initFrom := 0, -1
	for i, s := range p.Segments[:p.published] {
		initAt := offset
		dataAt := offset + len(s.Init)
		offset = dataAt + len(s.Data)
		newInit := s.Init != nil && (initFrom < 0 || !bytes.Equal(s.Init, p.Segments[initFrom].Init))
		if newInit {
			initFrom = i
		}
		if i < from {
			continue
		}
		if s.Discontinuity {
			b.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		if s.Encrypted {
			b.WriteString("#EXT-X-KEY:METHOD=AES-128,URI=\"key\"\n")
		}
		if newInit || s.Init != nil && i == from {
			if p.ByteRange {
				fmt.Fprintf(&b, "#EXT-X-MAP:URI=\"%s/all\",BYTERANGE=\"%d@%d\"\n", p.url, len(s.Init), initAt)
			} else {
				fmt.Fprintf(&b, "#EXT-X-MAP:URI=\"%s/%d.init\"\n", p.url, initFrom)
			}
		}
		if !s.Time.IsZero() {
			fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n", s.Time.Format("2006-01-02T15:04:05.000Z07:00"))
		}
		if s.Gap {
			b.WriteString("#EXT-X-GAP\n")
		}
		fmt.Fprintf(&b, "#EXTINF:%.3f,\n", s.Duration.Seconds())
		if p.ByteRange {
			fmt.Fprintf(&b, "#EXT-X-BYTERANGE:%d@%d\n%s/all\n", len(s.Data), dataAt, p.url)
		} else {
			fmt.Fprintf(&b, "%s/%d.seg\n", p.url, i)
		}
	}
	if p.published == len(p.Segments) && !p.Endless {
		b.WriteString("#EXT-X-ENDLIST\n")
	}
	return b.String()
}
