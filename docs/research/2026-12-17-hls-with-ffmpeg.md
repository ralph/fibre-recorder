# HLS read by ffmpeg (spike, 17 December 2026)

For steps 3 and 4 of [`plans/2026-12-17-ffmpeg-first.md`](../plans/2026-12-17-ffmpeg-first.md): can stage A
(decision 42h) read an HLS source itself, so that Go's HLS client, its separate-audio alignment and its packing of
AAC go? Tried with ffmpeg 9.1 against a local server (Python, logging every request), on synthetic streams made with
ffmpeg's own HLS muxer.

## Variants

A master playlist with two variants (640×360 and 320×180, muxed TS). ffmpeg makes one programme per variant, in the
playlist's order. `-map 0:p:1:u` (the second variant, usable streams only):

- requests: the master, both media playlists, **one segment of the unused variant** (to probe it), then only
  segments of the chosen one;
- result: 320×180 and AAC, as asked.

So the variant can be chosen by programme number. Which number fits `sources.max_height` needs the variants'
heights before ffmpeg starts: from the master's `RESOLUTION`, read by Go (text, no media), or from a probe of the
master (more requests: a segment of every variant).

## Separate audio

A master with a video variant and an `EXT-X-MEDIA` audio rendition (group `aud`). `-map 0:p:0:u` takes the video and
the rendition's audio. Both playlists and their segments are fetched; the result decodes without an error, audio and
video start 21 ms apart (as encoded). ffmpeg lines the two up by their timestamps itself: Go's `source/track.go`
(alignment by sequence number and time) isn't needed for this case.

## Live

A sliding playlist (window of 4 segments of 2 s, one more every 2 s), segment 5 answering 404, a discontinuity
after segment 6 to an encode whose timestamps start over.

- ffmpeg starts 3 segments from the live edge (`-live_start_index -3`, its default).
- The 404: "Failed to open segment 5", retried, then "failed too many times, skipping". ffmpeg goes on.
- The discontinuity: "timestamp discontinuity … new offset"; ffmpeg goes on.
- **Without `-copyts`** (as stage A runs in step 2): 28 pieces, times 0 to 28 s without a hole. The skipped segment's
  2 s are closed up, so the piece times don't show the gap; only the log line does.
- **With `-copyts`**: the segment muxer stops cutting after the discontinuity (the times go back), and everything
  after it lands in one piece. Not usable.

## What follows for the design

- **HLS goes to ffmpeg** with the master URL and `-map 0:p:N:u`, through the egress proxy (step 1). Go keeps
  choosing the variant from the master's text, as the channel M3U's text is Go's too. `internal/hls` shrinks to that.
- **Gaps:** without `-copyts`, a gap inside one connection shows only as ffmpeg's "skipping" line. Go can count those
  lines (a segment each, the target duration long, as far as known) or mark the run's gap as unknown and measure
  on the wall clock. Today's HLS client counts gaps exactly by sequence number. Spec §6.3 has to say which.
- **Program date-time:** ffmpeg doesn't hand on `EXT-X-PROGRAM-DATE-TIME`. Runs of HLS sources become undated:
  their times come from our clock, as for MPEG-TS. The end of the window by the stream's clock (decision 10's
  `maxLag` case) goes with it.
- **MPEG-TS over HTTP stays read by Go** and piped into stage A. Go has to look at the first bytes to tell MPEG-TS
  from HLS (content types can't be trusted), and some providers count connections, so it can't hang up and let
  ffmpeg connect again. What Go does with the bytes is only transport: it finds packet boundaries and notices an
  error page. ffmpeg's demuxer resyncs by itself, so the packet sync could go too, but not the sniff.
