# ffmpeg first: Go orchestrates, media tools do the media

The owner's principle (16 December 2026, decision 42): the Go binary is a coordinator. It schedules, starts and
supervises processes, keeps the files and the database, serves the API and enforces the network rules. It does no
codec or container work of its own. Everything media goes to ffmpeg and ffprobe; only where they can't, to another
open-source tool.

Today Go does a lot of media work: it reads MPEG-TS packets, runs an HLS client, packs AAC into MPEG-TS, watches for
codec changes, and reads MP4 boxes. A read-only review by Codex (GPT-6.3-Astra, 17 December 2026) went through all
of it: [`docs/research/2026-12-17-ffmpeg-first-review.md`](../research/2026-12-17-ffmpeg-first-review.md). This plan
is what we take from it, and in which order.

## What stays in Go

Scheduling, the guide, M3U and XMLTV, conflicts, the household, the API and auth, playback sessions and HTTP
serving, crash-safe storage (`run.json`, finalize's commit point, `mp4_pending`), the disk reserve, thumbnails (they
already only call ffmpeg), and the network rules of decisions 3 and 24.

## What goes

| Package | Lines | Goes to |
|---|---:|---|
| `internal/source` | 1,573 | ffmpeg reads the source itself (`-i URL`, its HLS demuxer) |
| `internal/mpegts` | 714 | ffmpeg's MPEG-TS demuxer |
| `internal/hls` | 335 | ffmpeg's HLS demuxer (the M3U of channels stays) |
| `internal/mediatime` | 68 | ffmpeg's timestamps |
| `internal/mp4` | 433 | ffprobe, and for the final index see step 6 |
| `internal/ffmpeg` queues, `recorder` sampling | ~400 | gone with the pipes |

About 3,500 of 15,800 lines. The tests that describe hard cases (packed AAC across the wrap, separate audio with other
sequence numbers, a segment cut short, an added Dolby track) stay as tests of the new pipeline.

## Decisions

1. **ffmpeg gets the network, through Go** (supersedes the media part of decision 11). ffmpeg opens the stream URL
   itself, also every playlist and segment of an HLS source. It does so through a forward proxy that the recorder
   runs on `127.0.0.1` (`-http_proxy`), and the proxy dials with the `egress` dialer. So every connection, also
   redirects and nested playlists, is checked at connect time as now (decisions 3 and 24), and Go relays bytes it
   doesn't look into. HTTPS goes through `CONNECT`, so TLS stays between ffmpeg and the source. ffmpeg gets
   `-protocol_whitelist http,https,tls,tcp,httpproxy`, and nothing else (no `file`, no `rtmp`). Checked on 17 December:
   ffmpeg 9.1 sends an HLS source's playlist and segment requests through `-http_proxy`.
   - The proxy accepts only its own captures: a random password per capture, asked for with a `407` challenge
     (ffmpeg answered a plain request without credentials; it sends them after a challenge, to be checked in step 1).
   - The stream URL is in ffmpeg's arguments and its stderr. Logs, errors and events redact it as they do now
     (no token, playlist address or media URL in a log).
2. **One ffmpeg process per run, Go supervises it.** It writes the run's fMP4 segments and playlist as today (`-f hls
   -hls_segment_type fmp4 -hls_segment_options use_editlist=0`, decision 28). Go reads ffmpeg's playlist and
   `-progress pipe:1`, commits segments to `run.json` and restarts ffmpeg after an error, with backoff, and with a
   fresh URL from the playlist. ffmpeg's own reconnects stay short (or off), so an interruption is a run boundary Go
   sees and can count as a gap.
3. **One connection to the source.** No separate ffprobe of the remote URL: ffmpeg probes the stream it records
   (decision 13's connection limit). Track selection (spec §6.2) stays as it is, applied to what ffmpeg reports.
4. **Format changes stay a run boundary** (spec §6.3, decisions 22 and 27). The guarantee stays; who detects the
   change moves to ffmpeg. How exactly is the one real unknown (step 4): ffmpeg's per-packet output (`-f framecrc`
   on a second output shows new extradata as side data), its log of new streams, or a small worker on libavformat.
   Until it is solved, sources whose format changes keep the old path.
5. **Packed AAC goes to ffmpeg's HLS demuxer** (supersedes decision 38): it reads the ID3 timestamps itself. Codex
   checked it with ffprobe 9.1: correct for normal segments, wrong first timestamp for very short ones unless
   `-seg_format_options` probes less. Decision 38's cases become acceptance tests.
6. **The finished file stays one MP4 with a byte-range index** (decision 4; M0: ffmpeg's `single_file` HLS output
   can't be seeked in VLC). What reads the MP4 instead of `internal/mp4` is open: ffprobe for durations and counts;
   for the fragment offsets of the index, Bento4 (`mp4dump`, `mp4dash --hls --no-split`), GPAC (MP4Box) or ffmpeg's
   muxer reporting them. To be tried against M0's device matrix (step 6). Until then `internal/mp4` stays.
7. **The old path stays until the new one has passed the same tests,** then it is deleted. Recordings made before
   keep working; nothing has to be made again.
8. **ffmpeg 6.1 stays the oldest supported**, unless a step needs an option it lacks; then the guides and the image
   move up, and the step says so.

## Steps

Each step is one pull request, with tests, the review round and its own decision in `decisions.md` where it changes
one.

1. **Egress proxy for ffmpeg.** `internal/egress` gets a proxy (HTTP forward and `CONNECT`) on `127.0.0.1`, per
   capture credentials, the same policy and timeouts as the client, redacted logs. Tests with the existing fake
   servers: allowed, refused (loopback, link-local, own addresses, DNS rebinding), redirects, `CONNECT`.
2. **MPEG-TS over HTTP with ffmpeg reading it.** A capture backend that gives ffmpeg the URL and the proxy;
   supervision, gaps, the end of the window, `run.json` as now. Sources with a format change still go the old way
   until step 4. Delete what only this path used.
3. **HLS with ffmpeg reading it**, muxed and with separate audio (TS, fMP4, packed AAC): variant choice by
   `sources.max_height` from ffmpeg's view of the master playlist, `-live_start_index`, program date-time for the end
   of the window. Then `internal/hls`, `source/hls.go`, `source/track.go`, `source/packed.go`, `mpegts/writer.go` go.
4. **Format changes detected by ffmpeg.** Prototype the candidates from decision 4 against the fixtures (resolution
   change, added Dolby track, new PMT), pick one, then `internal/mpegts` and the pipe queues go.
5. **Finalize without our MP4 reader, part 1:** validation (tracks, counts, durations) with ffprobe, counts taken
   at capture time where ffmpeg reports them.
6. **Finalize without our MP4 reader, part 2:** the byte-range index from a tool (decision 6), checked on AVPlayer and
   VLC as in M0. Then `internal/mp4` goes.

## Open

- RTP and UDP multicast sources aren't supported today. When they come, they are ffmpeg inputs too (`udp://`,
  `rtp://`), with a source policy of their own that's off by default.
- The HLS client's exact guarantees (resume at the next sequence number across a restart, gaps counted to the second,
  variant pinned when URLs change) may get looser with ffmpeg's demuxer. Step 3 says what changes, and the spec
  follows.
- Smaller things Codex saw outside the media code (scheduler persistence, mDNS, config reflection) aren't part of
  this plan.
