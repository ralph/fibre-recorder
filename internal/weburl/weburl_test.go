package weburl

import (
	"net/url"
	"strings"
	"testing"
)

func TestAbs(t *testing.T) {
	base, _ := url.Parse("http://iptv.example.invalid/dir/list.m3u?u=1")
	cases := []struct {
		ref  string
		base *url.URL
		want string
	}{
		{"https://cdn.example.invalid/a.ts", nil, "https://cdn.example.invalid/a.ts"},
		{" http://cdn.example.invalid/a.ts ", nil, "http://cdn.example.invalid/a.ts"},
		{"a.ts", base, "http://iptv.example.invalid/dir/a.ts"},
		{"/live/a.ts", base, "http://iptv.example.invalid/live/a.ts"},
		{"a.ts", nil, ""},
		{"ftp://cdn.example.invalid/a.ts", nil, ""},
		{"rtmp://cdn.example.invalid/a", base, ""},
		{"http://", nil, ""},
		{"http://:80/", nil, ""},
		{"//::", base, ""},
		{"Subscription expired", base, ""},
		{"<b>expired</b>", base, ""},
		{"a%20b.ts", base, "http://iptv.example.invalid/dir/a%20b.ts"},
		{"", base, ""},
		{"http://cdn.example.invalid/" + strings.Repeat("x", 100), nil, ""},
	}
	for _, c := range cases {
		if got := Abs(c.ref, c.base, 100); got != c.want {
			t.Errorf("Abs(%q) = %q, want %q", c.ref, got, c.want)
		}
	}
}
