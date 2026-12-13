package logging

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestSecretNeverPrints(t *testing.T) {
	var buf bytes.Buffer
	New(&buf, slog.LevelInfo).Info("paired", "token", Secret("s3cret-token"))
	out := buf.String() + fmt.Sprintf("%v %s %#v %q %x %d %+v", Secret("s3cret-token"), Secret("s3cret-token"), Secret("s3cret-token"), Secret("s3cret-token"), Secret("s3cret-token"), Secret("s3cret-token"), struct{ T Secret }{"s3cret-token"})
	if strings.Contains(out, "s3cret") {
		t.Fatalf("secret leaked: %s", out)
	}
}

func TestRedactURL(t *testing.T) {
	cases := map[string]string{
		"http://user:pw@iptv.example.invalid:8080/get.php?username=u&password=p": "http://iptv.example.invalid:8080/•••",
		"https://example.invalid/list.m3u":                                       "https://example.invalid/•••",
		"not a url":                                                              "•••",
		"":                                                                       "•••",
	}
	for in, want := range cases {
		if got := RedactURL(in); got != want {
			t.Errorf("RedactURL(%q) = %q, want %q", in, got, want)
		}
	}
}
