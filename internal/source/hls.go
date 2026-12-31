package source

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/ralph/fibre-recorder/internal/egress"
	"github.com/ralph/fibre-recorder/internal/hls"
	"github.com/ralph/fibre-recorder/internal/subtitles"
)

// connectHLS picks what to record of an HLS stream and hands it over to
// ffmpeg as a master playlist of its own: the variant (the one recorded
// before, if it's still there), its audio rendition, and the addresses
// their playlists answered at. It loads those media playlists once, to see
// that they can be recorded and how far behind the live edge ffmpeg starts.
func (l *Live) connectHLS(ctx context.Context, header http.Header, body []byte, base *url.URL) error {
	p, err := parsePlaylist(body, base)
	if err != nil {
		return err
	}
	media, mediaURL := p.Media, base.String()
	var variant hls.Variant
	var audio hls.Rendition
	var audioURL string
	var subs []subtitles.Track
	if p.Master != nil {
		var ok bool
		if variant, ok = sameVariant(p.Master.Variants, l.variant); !ok {
			variant = pickVariant(p.Master.Variants, l.o.MaxHeight)
		}
		audio = pickAudio(p.Master.Audio, variant)
		subs = pickSubtitles(p, variant)
		var mp *hls.Playlist
		if mp, mediaURL, err = l.mediaPlaylist(ctx, header, p.URL(variant.URI)); err != nil {
			return err
		}
		media = mp.Media
		if audio.URI != "" {
			if _, audioURL, err = l.mediaPlaylist(ctx, header, p.URL(audio.URI)); err != nil {
				return err
			}
		}
	} else if err := recordable(media); err != nil {
		return err
	}
	list, err := handover(mediaURL, audioURL, variant.Bandwidth, audio.Language)
	if err != nil {
		return err
	}
	l.variant = variant
	l.conn = &handedOver{chunk: &Chunk{Playlist: list, Header: header, Boundary: true, Behind: behind(media), Subtitles: subs}}
	return nil
}

// mediaPlaylist loads the media playlist at uri, checks it, and returns it
// with the address it answered at.
func (l *Live) mediaPlaylist(ctx context.Context, header http.Header, uri string) (*hls.Playlist, string, error) {
	if uri == "" {
		return nil, "", errors.New("the HLS master playlist has no http or https URL for the stream")
	}
	b, err := open(ctx, l.o.Fetch, l.o.Clock, egress.Request{URL: uri, Header: header, Limit: egress.MaxHLSPlaylist})
	if err != nil {
		return nil, "", err
	}
	defer b.Close()
	body, err := b.during(ctx, b.all)
	if err != nil {
		return nil, "", err
	}
	p, err := parsePlaylist(body, b.url)
	if err != nil {
		return nil, "", err
	}
	if p.Media == nil {
		return nil, "", fmt.Errorf("%w: a master playlist where a media playlist belongs", ErrUnsupported)
	}
	return p, b.url.String(), recordable(p.Media)
}

// recordable reports why ffmpeg can't record a media playlist, if it can't.
func recordable(m *hls.Media) error {
	for _, s := range m.Segments {
		if s.Encrypted || s.Map.Encrypted {
			return fmt.Errorf("%w: encrypted HLS", ErrUnsupported)
		}
	}
	return nil
}

// behind is how much media ffmpeg starts behind the live edge: it starts
// three segments from the end, or at the start of a finished playlist.
func behind(m *hls.Media) time.Duration {
	if m.Ended {
		return 0
	}
	var d time.Duration
	for _, s := range m.Segments[max(len(m.Segments)-3, 0):] {
		d += s.Duration
	}
	return d
}

// handover writes the master playlist that ffmpeg reads: the media
// playlist at mediaURL, with the audio at audioURL if that isn't "".
func handover(mediaURL, audioURL string, bandwidth int64, language string) ([]byte, error) {
	for _, u := range []string{mediaURL, audioURL} {
		if strings.ContainsAny(u, "\"\r\n") {
			return nil, fmt.Errorf("%w: an HLS address that doesn't fit into a playlist", ErrUnsupported)
		}
	}
	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	stream := fmt.Sprintf("#EXT-X-STREAM-INF:BANDWIDTH=%d", max(bandwidth, 1))
	if audioURL != "" {
		b.WriteString(`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="audio",DEFAULT=YES,AUTOSELECT=YES`)
		if language != "" && !strings.ContainsAny(language, "\"\r\n") {
			fmt.Fprintf(&b, `,LANGUAGE="%s"`, language)
		}
		fmt.Fprintf(&b, ",URI=\"%s\"\n", audioURL)
		stream += `,AUDIO="audio"`
	}
	fmt.Fprintf(&b, "%s\n%s\n", stream, mediaURL)
	return []byte(b.String()), nil
}

// handedOver is a connection that has handed its stream over to ffmpeg.
type handedOver struct{ chunk *Chunk }

func (h *handedOver) next(ctx context.Context) (Chunk, error) {
	if c := h.chunk; c != nil {
		h.chunk = nil
		return *c, nil
	}
	<-ctx.Done() // ffmpeg has the stream now
	return Chunk{}, ctx.Err()
}

func (h *handedOver) close() {}

// pickVariant picks the highest bandwidth among the variants no taller than
// maxHeight (0: no limit), then among those that don't give a height; if
// all are taller, the lowest picture. Audio-only variants count only when
// there is nothing else.
func pickVariant(vs []hls.Variant, maxHeight int) hls.Variant {
	if maxHeight == 1080 {
		maxHeight = 1088 // how H.264 codes 1080 lines, and some say so
	}
	rank := func(v hls.Variant) int { // the lowest wins
		switch {
		case audioOnly(v):
			return math.MaxInt
		case maxHeight > 0 && v.Height > maxHeight:
			return v.Height
		case maxHeight > 0 && v.Height == 0:
			return 1
		}
		return 0
	}
	return slices.MinFunc(vs, func(a, b hls.Variant) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(b.Bandwidth, a.Bandwidth))
	})
}

// audioOnly reports whether a variant says it has no picture.
func audioOnly(v hls.Variant) bool {
	if v.Height > 0 || v.Codecs == "" {
		return false
	}
	for c := range strings.SplitSeq(v.Codecs, ",") {
		kind, _, _ := strings.Cut(strings.TrimSpace(c), ".")
		switch kind {
		case "mp4a", "ac-3", "ec-3", "ac-4", "Opus", "opus", "fLaC", "flac":
		default:
			return false
		}
	}
	return true
}

// sameVariant finds a variant again after a reconnect, whatever its URI. If
// there are several, or its subtitles have changed, the one with the same
// subtitles comes first.
func sameVariant(vs []hls.Variant, pin hls.Variant) (found hls.Variant, ok bool) {
	if pin.URI == "" {
		return found, false
	}
	for _, v := range vs {
		same := v
		same.URI, same.SubtitleGroup = pin.URI, pin.SubtitleGroup
		if same == pin && (!ok || v.SubtitleGroup == pin.SubtitleGroup) {
			if found, ok = v, true; v.SubtitleGroup == pin.SubtitleGroup {
				break
			}
		}
	}
	return found, ok
}

// pickAudio picks the variant's audio rendition, the default one if there
// is one. Without a URI the audio is inside the variant.
func pickAudio(rs []hls.Rendition, v hls.Variant) (best hls.Rendition) {
	score := func(r hls.Rendition) int {
		switch {
		case r.Default:
			return 2
		case r.Autoselect:
			return 1
		}
		return 0
	}
	found := false
	for _, r := range rs {
		if v.AudioGroup == "" || r.Group != v.AudioGroup {
			continue
		}
		if r.URI == v.URI {
			r.URI = "" // an audio-only variant is its own rendition
		}
		if !found || score(r) > score(best) {
			best, found = r, true
		}
	}
	return best
}

// maxSubtitles is how many subtitle tracks are recorded.
const maxSubtitles = 20

// pickSubtitles are the variant's subtitles, all of them.
func pickSubtitles(p *hls.Playlist, v hls.Variant) (out []subtitles.Track) {
	for _, r := range p.Master.Subtitles {
		u := p.URL(r.URI)
		if v.SubtitleGroup == "" || r.Group != v.SubtitleGroup || r.URI == "" || u == "" || len(out) == maxSubtitles {
			continue
		}
		out = append(out, subtitles.Track{URL: u, Info: subtitles.Info{
			Name: r.Name, Language: r.Language, Forced: r.Forced, Characteristics: r.Characteristics,
		}})
	}
	return out
}
