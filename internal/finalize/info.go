package finalize

import (
	"time"

	"github.com/ralph/fibre-recorder/internal/recorder"
)

const infoVersion = 1

// Info describes a recording, so that its folder can be understood without
// the database: it's recording.json. The caller fills in all but Version and
// Parts. There are no URLs in it.
type Info struct {
	Version int    `json:"version"`
	ID      string `json:"id"`
	Title   string `json:"title"`
	Channel string `json:"channel"`
	// Start and End are the times asked for, with padding.
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	// Programme is the guide's entry, if it was recorded from one.
	Programme *Programme        `json:"programme,omitempty"`
	Outcome   recorder.Outcome  `json:"outcome"`
	Reasons   []recorder.Reason `json:"reasons,omitempty"`
	Parts     []Part            `json:"parts"`
}

// Programme is what the guide said when the recording was made.
type Programme struct {
	Title       string    `json:"title"`
	Subtitle    string    `json:"subtitle,omitempty"`
	Description string    `json:"description,omitempty"`
	Episode     string    `json:"episode,omitempty"`
	Start       time.Time `json:"start"`
	End         time.Time `json:"end"`
}

// Part is one of the recording's video files.
type Part struct {
	File      string           `json:"file"`
	StartedAt time.Time        `json:"started_at"`
	Seconds   float64          `json:"seconds"`
	Bytes     int64            `json:"bytes"`
	Tracks    []recorder.Track `json:"tracks"`
	Subtitles []Subtitles      `json:"subtitles,omitempty"`
}

func (p Part) duration() time.Duration { return time.Duration(p.Seconds * float64(time.Second)) }

// Duration is the length of all parts together.
func (i Info) Duration() (d time.Duration) {
	for _, p := range i.Parts {
		d += p.duration()
	}
	return d
}

// Bytes is the size of all parts together.
func (i Info) Bytes() (n int64) {
	for _, p := range i.Parts {
		n += p.Bytes
	}
	return n
}
