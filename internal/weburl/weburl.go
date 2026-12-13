// Package weburl checks the http and https URLs that clients, playlists and
// guides hand the recorder.
package weburl

import (
	"net/url"
	"strings"
)

// Abs resolves ref against base (nil: ref must be absolute) and returns it
// if it is an http or https URL with a host, at most max bytes long, that
// parses again; otherwise "". Resolving can produce text no parser accepts
// ("//::" against a base), hence the second parse.
func Abs(ref string, base *url.URL, max int) string {
	ref = strings.TrimSpace(ref)
	// Whitespace, quotes and angle brackets never appear in a URL: such a
	// line is text ("Subscription expired", markup), not a relative path.
	if ref == "" || len(ref) > max || strings.ContainsAny(ref, " \t\"<>") {
		return ""
	}
	u, err := url.Parse(ref)
	if err != nil {
		return ""
	}
	if base != nil {
		u = base.ResolveReference(u)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return ""
	}
	out := u.String()
	if _, err := url.Parse(out); err != nil || len(out) > max {
		return ""
	}
	return out
}
