package subtitles

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

func ms(n int64) time.Duration { return time.Duration(n) * time.Millisecond }

func TestParse(t *testing.T) {
	f, err := Parse([]byte("\ufeffWEBVTT - x\r\nX-TIMESTAMP-MAP=LOCAL:265:07:17.176,MPEGTS:183000\r\n\r\n" +
		"STYLE\r\n::cue(.a) { color: red }\r\n\r\nNOTE\r\nnot this\r\n\r\n" +
		"265:07:18.176 --> 265:07:20.000 position:50%  line:83.33%\r\n<c.cyan>Two</c>\r\nlines\r\n\r\n\r\n" +
		"name\r\n265:07:20.000 --> 265:07:21.000\r\nNamed\r\n\r\n" +
		"265:07:21.000 --> 265:07:20.000\r\nBackwards\r\n\r\n265:07:21.000 --> 265:07:22.000\r\n\r\n265:7:x --> 1\r\nBad"))
	if err != nil {
		t.Fatal(err)
	}
	want := []Cue{
		{ms(3033), ms(4857), "position:50% line:83.33%", "<c.cyan>Two</c>\nlines"},
		{ms(4857), ms(5857), "", "Named"},
	}
	for i := range f.Cues {
		f.Cues[i].Start, f.Cues[i].End = f.Cues[i].Start.Round(time.Millisecond), f.Cues[i].End.Round(time.Millisecond)
	}
	if !slices.Equal(f.Cues, want) || f.Style != "STYLE\n::cue(.a) { color: red }\n\n" {
		t.Errorf("got %+v", f)
	}
}

func TestParseHeader(t *testing.T) {
	for body, want := range map[string]string{
		"WEBVTT": "[]",
		"WEBVTT\n00:01.000 --> 00:02.000\nNo blank line":                                                           "[{1s 2s  No blank line}]",
		"WEBVTT\n\n00:01.000 --> 00:02.000\nNo map":                                                                "[{1s 2s  No map}]",
		"WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:900000,LOCAL:00:00:00.000\n\n00:01.000 --> 00:02.000\nThe other way round": "[{11s 12s  The other way round}]",
	} {
		f, err := Parse([]byte(body))
		if err != nil || fmt.Sprint(f.Cues) != want {
			t.Errorf("%q: %v, %v", body, f, err)
		}
	}
	for _, body := range []string{"", "<html>", "WEBVTTX\n", "<?xml version=\"1.0\"?><tt/>"} {
		if _, err := Parse([]byte(body)); !errors.Is(err, ErrNotWebVTT) {
			t.Errorf("%q: %v", body, err)
		}
	}
	if _, err := Parse([]byte("WEBVTT\nX-TIMESTAMP-MAP=LOCAL:x,MPEGTS:1\n\n")); err == nil {
		t.Error("a bad map was taken")
	}
}

// What we write, we read back as it was.
func FuzzParse(f *testing.F) {
	f.Add([]byte("WEBVTT\n\nSTYLE\na\n\n1\n00:01.000 --> 00:02.000 line:1\nx\ny\n\n"))
	f.Fuzz(func(t *testing.T, body []byte) {
		one, err := Parse(body)
		if err != nil {
			return
		}
		out := Header(one.Style)
		for i, c := range one.Cues {
			if c.Start < 0 {
				return
			}
			one.Cues[i].Start, one.Cues[i].End = c.Start.Round(time.Millisecond), c.End.Round(time.Millisecond)
			out = AppendCue(out, c)
		}
		two, err := Parse(out)
		if err != nil || two.Style != one.Style || !slices.Equal(one.Cues, two.Cues) {
			t.Errorf("%q\nbecame %+v\nnot    %+v (%v)", out, two, one, err)
		}
	})
}

func TestTidy(t *testing.T) {
	cue := func(from, to time.Duration, text string) Cue {
		return Cue{Start: from * time.Second, End: to * time.Second, Text: text}
	}
	got := Tidy([]Cue{cue(5, 6, "a"), cue(1, 2, "a"), cue(1, 3, "b"), cue(2, 4, "a"), cue(1, 2, "a")})
	if want := []Cue{cue(1, 4, "a"), cue(1, 3, "b"), cue(5, 6, "a")}; !slices.Equal(got, want) {
		t.Errorf("%v", got)
	}
}
