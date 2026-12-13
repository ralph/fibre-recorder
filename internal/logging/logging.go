// Package logging builds the server's logger and keeps secrets out of logs.
package logging

import (
	"io"
	"log/slog"
	"net/url"
)

// New returns a text logger writing to w.
func New(w io.Writer, level slog.Level) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level}))
}

// Secret is a string that never prints: in logs, %v and %s it shows "•••".
// Use it for tokens, session ids and pairing codes.
type Secret string

func (Secret) LogValue() slog.Value { return slog.StringValue("•••") }
func (Secret) String() string       { return "•••" }

// RedactURL keeps only the scheme and host of a URL, so playlist, guide and
// stream addresses (which can carry credentials in the path or query) can be
// logged safely. Anything unparsable becomes "•••".
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "•••"
	}
	return u.Scheme + "://" + u.Host + "/•••"
}
