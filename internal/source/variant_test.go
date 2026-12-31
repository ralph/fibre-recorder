package source

import (
	"testing"

	"github.com/ralph/fibre-recorder/internal/hls"
)

func TestSameVariant(t *testing.T) {
	v := func(uri, subs string) hls.Variant { return hls.Variant{URI: uri, Bandwidth: 5, SubtitleGroup: subs} }
	vs := []hls.Variant{{URI: "x", Bandwidth: 1}, v("1", "a"), v("2", "b")}
	for subs, want := range map[string]string{"a": "1", "b": "2", "gone": "1"} {
		if got, ok := sameVariant(vs, v("old", subs)); !ok || got.URI != want {
			t.Errorf("%s: %+v", subs, got)
		}
	}
	if _, ok := sameVariant(vs, hls.Variant{}); ok {
		t.Error("found one without a pin")
	}
}
