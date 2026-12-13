package finalize

import (
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Folder names the folder of a recording, relative to the one for all of
// them: 2026/Channel - Title - 2026-12-13 20.15 [1a2b3c4d]. start counts in
// its own time zone. The id keeps two recordings apart; its end does, since
// it starts with the time (UUIDv7).
//
// People open these folders over the network, from Windows as well, and some
// NAS allow only 143 bytes per name on encrypted volumes.
func Folder(channel, title string, start time.Time, id string) string {
	id = clean(id, 64)
	name := start.Format("2006-01-02 15.04") + " [" + id[max(0, len(id)-8):] + "]"
	if title = clean(title, 66); title != "" {
		name = title + " - " + name
	}
	if channel = clean(channel, 40); channel != "" {
		name = channel + " - " + name
	}
	// For Windows, NUL.tv is the device NUL as well.
	if first, _, _ := strings.Cut(name, "."); device.MatchString(first) {
		name = "_" + name
	}
	return filepath.Join(start.Format("2006"), name)
}

var device = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])$`)

// clean makes text fit for a file name, with at most limit bytes.
func clean(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case strings.ContainsRune(`/\:*?"<>|`, r):
			return '-'
		case r == utf8.RuneError || !unicode.IsPrint(r): // line breaks, controls, direction marks
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	for len(s) > limit {
		_, n := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-n]
	}
	// Windows drops dots and spaces at the end, and a dot at the start hides.
	return strings.Trim(s, ". ")
}
