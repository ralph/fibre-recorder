package egress

import (
	"errors"
	"fmt"
	"net/url"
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
	base, _ := url.Parse(media.url)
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
	held := 0
	for a := range g.byURL {
		held += len(a) + addressCost
	}
	if g.size != held || len(g.targets) != len(g.byURL) || len(g.targets) != 2+100*keepVersions {
		t.Errorf("%d bytes instead of %d, %d addresses, %d ids", g.size, held, len(g.targets), len(g.byURL))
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

// A playlist can't take more memory than the limit, and one that was
// refused leaves nothing behind.
func TestGrantLimits(t *testing.T) {
	g := newGrant(t.Context(), nil)
	long, _ := url.Parse("https://tv.example/" + strings.Repeat("x", 8000) + "/media.m3u8")
	list := func(n, from int) string {
		var s strings.Builder
		s.WriteString("#EXTM3U\n")
		for i := range n {
			fmt.Fprintf(&s, "%d\n", from+i)
		}
		return s.String()
	}
	if _, err := g.rewrite([]byte(list(7000, 0)), long, &g.root); !errors.Is(err, errTooManyAddresses) {
		t.Fatal(err)
	}
	if g.size != 0 || len(g.targets) != 0 || len(g.byURL) != 0 {
		t.Errorf("%d bytes, %d addresses left", g.size, len(g.targets))
	}
	// Each fits alone: older versions make room.
	for i := range 5 {
		mustRewrite(t, g, list(4000, i*4000), long, &g.root)
		if g.size > maxHeld {
			t.Fatalf("%d bytes", g.size)
		}
	}
	if _, err := g.rewrite([]byte(strings.Repeat("a\n", maxAddresses+1)), long, &g.root); !errors.Is(err, errTooManyAddresses) {
		t.Error(err)
	}
	if a := mustRewrite(t, g, strings.Repeat("y", maxAddress), long, &g.root); !strings.HasSuffix(a[0], "/unknown") {
		t.Errorf("%s", a[0])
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
