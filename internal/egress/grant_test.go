package egress

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
)

func mustRewrite(t *testing.T, g *grant, list string, base *url.URL, id *target) []string {
	t.Helper()
	b, err := g.rewrite([]byte(list), base, id)
	if err != nil {
		t.Fatal(err)
	}
	return addresses(string(b))
}

func knows(g *grant, address string) bool {
	u, _ := url.Parse(address)
	_, ok := g.target(u.Path)
	return ok
}

// Segments whose addresses change with each load don't pile up, and ffmpeg
// can still ask for those of the last few versions.
func TestGrantForgetsOldAddresses(t *testing.T) {
	g := newGrant(t.Context(), nil)
	variant := mustRewrite(t, g, string(master("https://tv.example/live/media.m3u8")), nil, &g.root)[0]
	u, _ := url.Parse(variant)
	media, _ := g.target(u.Path)
	base, _ := url.Parse(media.url())
	seen := map[string]bool{}
	var versions [][]string
	for load := range 50 {
		var s strings.Builder
		s.WriteString("#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n")
		for i := range 100 {
			fmt.Fprintf(&s, "#EXTINF:2,\n%d.ts?token=%03d\n", load+i, load)
		}
		v := mustRewrite(t, g, s.String(), base, media)
		for _, a := range v {
			if seen[a] {
				t.Fatalf("%s stands for two addresses", a)
			}
			seen[a] = true
		}
		versions = append(versions, v)
	}
	checkSize(t, g)
	if len(g.targets) != 2+100*keepVersions {
		t.Errorf("%d addresses", len(g.targets))
	}
	for i, v := range versions {
		if want := i >= len(versions)-keepVersions; knows(g, v[0]) != want || knows(g, v[99]) != want {
			t.Errorf("version %d: known %v", i, !want)
		}
	}
	if !knows(g, variant) {
		t.Error("the media playlist is gone")
	}
}

// An address that stays keeps its number.
func TestGrantKeepsNumbers(t *testing.T) {
	g := newGrant(t.Context(), nil)
	base, _ := url.Parse("https://tv.example/live/media.m3u8")
	first := mustRewrite(t, g, "#EXTM3U\n1.ts\n2.ts\n2.ts\n", base, &g.root)
	for range 2 * keepVersions {
		if again := mustRewrite(t, g, "#EXTM3U\n2.ts\n3.ts\n", base, &g.root); again[0] != first[1] {
			t.Fatalf("%s became %s", first[1], again[0])
		}
	}
	if knows(g, first[0]) || !knows(g, first[1]) {
		t.Error("1.ts is known, or 2.ts isn't")
	}
}

// checkSize counts again what the grant holds.
func checkSize(t *testing.T, g *grant) {
	t.Helper()
	size, bases := 0, map[string]bool{}
	for r, k := range g.known {
		if g.targets[k.id] != k {
			t.Errorf("%d isn't known by its number", k.id)
		}
		size += len(r.ref) + targetCost
		bases[r.base] = true
	}
	for b := range bases {
		size += len(b)
	}
	if g.size != size || len(g.targets) != len(g.known) || len(g.bases) != len(bases) {
		t.Errorf("%d bytes instead of %d, %d addresses, %d known, %d bases instead of %d", g.size, size, len(g.targets), len(g.known), len(g.bases), len(bases))
	}
}

func numbered(n, from int) string {
	var s strings.Builder
	s.WriteString("#EXTM3U\n")
	for i := range n {
		fmt.Fprintf(&s, "%d.ts\n", from+i)
	}
	return s.String()
}

// Long playlists, each with a long address of its own: only old versions
// make room, and never the last one of a playlist.
func TestGrantMakesRoom(t *testing.T) {
	g := newGrant(t.Context(), nil)
	var media []*target
	for _, a := range mustRewrite(t, g, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nhttps://tv.example/v.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=2\nhttps://tv.example/a.m3u8\n", nil, &g.root) {
		u, _ := url.Parse(a)
		m, _ := g.target(u.Path)
		media = append(media, m)
	}
	for load := range 3 {
		var last []string
		for i, m := range media {
			from, _ := url.Parse(fmt.Sprintf("https://tv.example/%d/%s/media.m3u8", i, strings.Repeat("x", 2000)))
			last = append(last, mustRewrite(t, g, numbered(43_200, load*43_200), from, m)[0])
		}
		for _, a := range last {
			if !knows(g, a) {
				t.Errorf("load %d: %s is gone", load, a)
			}
		}
		checkSize(t, g)
	}
	if len(g.targets) != 2+2*43_200 {
		t.Errorf("%d addresses", len(g.targets))
	}
}

// A reload that is refused leaves nothing behind, and the addresses of the
// one before stay.
func TestGrantRefuses(t *testing.T) {
	g := newGrant(t.Context(), nil)
	from, _ := url.Parse("https://tv.example/media.m3u8")
	good := mustRewrite(t, g, numbered(10, 0), from, &g.root)
	for name, list := range map[string]string{
		"many":     numbered(maxAddresses+1, 100),
		"repeated": strings.Repeat("a.ts\n", maxAddresses+1),
		"no URLs":  strings.Repeat(":\n", maxAddresses+1),
		"one tag":  "#EXT-X-KEY" + strings.Repeat(`,URI="a.ts"`, maxAddresses+1),
	} {
		if _, err := g.rewrite([]byte(list), from, &g.root); !errors.Is(err, errTooManyAddresses) {
			t.Errorf("%s: %v", name, err)
		}
		if checkSize(t, g); len(g.targets) != 10 || !knows(g, good[9]) {
			t.Errorf("%s: %d addresses", name, len(g.targets))
		}
	}
}

// A new token in the playlist's own address changes nothing for what is
// relative to it.
func TestGrantIgnoresThePlaylistsQuery(t *testing.T) {
	g := newGrant(t.Context(), nil)
	a, _ := url.Parse("https://tv.example/media.m3u8?token=1")
	b, _ := url.Parse("https://tv.example/media.m3u8?token=2")
	first, second := mustRewrite(t, g, numbered(1, 0), a, &g.root), mustRewrite(t, g, numbered(1, 0), b, &g.root)
	u, _ := url.Parse(first[0])
	if seg, ok := g.target(u.Path); first[0] != second[0] || !ok || seg.url() != "https://tv.example/0.ts" {
		t.Errorf("%s, then %s", first[0], second[0])
	}
}

// A playlist that comes from a new path each time: what it lists in full, or
// from the host's root, keeps its number, and resolves as before.
func TestGrantFollowsNewPaths(t *testing.T) {
	g := newGrant(t.Context(), nil)
	const list = "#EXTM3U\nhttps://c.example/live/../1.ts\n/2.ts\n//d.example/3.ts\n4.ts\n?5.ts\n/6.ts?a=http://x/\n"
	var was []string
	for _, dir := range []string{"s1/", "s2/", ""} {
		from, _ := url.Parse("https://tv.example/" + dir + "?token=" + dir)
		got := mustRewrite(t, g, list, from, &g.root)
		var urls []string
		for _, a := range got {
			u, _ := url.Parse(a)
			k, ok := g.target(u.Path)
			if !ok {
				t.Fatalf("%s is unknown", a)
			}
			urls = append(urls, k.url())
		}
		here := "https://tv.example/" + dir
		want := []string{"https://c.example/1.ts", "https://tv.example/2.ts", "https://d.example/3.ts", here + "4.ts", here + "?5.ts", "https://tv.example/6.ts?a=http://x/"}
		if !slices.Equal(urls, want) {
			t.Errorf("%q", urls)
		}
		if was != nil && (!slices.Equal(was[:3], got[:3]) || was[5] != got[5] || was[3] == got[3]) {
			t.Errorf("%q, then %q", was, got)
		}
		was = got
		checkSize(t, g)
	}
}

// A playlist whose address went while it was loaded leaves nothing behind.
func TestGrantPlaylistGone(t *testing.T) {
	g := newGrant(t.Context(), nil)
	media := &target{id: 7, playlist: true}
	if _, err := g.rewrite([]byte("#EXTM3U\n1.ts\n"), nil, media); !errors.Is(err, errGone) || g.size != 0 {
		t.Errorf("%v, %d bytes", err, g.size)
	}
}
