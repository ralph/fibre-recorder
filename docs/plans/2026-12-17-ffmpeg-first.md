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
| `internal/mp4` | 433 | ffprobe (steps 5 and 6, done) |
| `internal/ffmpeg` queues, `recorder` sampling | ~400 | gone with the pipes |

About 3,500 of 15,800 lines. The tests that describe hard cases (packed AAC across the wrap, separate audio with other
sequence numbers, a segment cut short, an added Dolby track) stay as tests of the new pipeline.

## Decisions

1. **ffmpeg gets the network, through Go** (supersedes the media part of decision 11). ffmpeg opens the stream URL
   itself, also every playlist and segment of an HLS source. It does so through a forward proxy that the recorder
   runs on `127.0.0.1`, and the proxy dials with the `egress` dialer. So every connection, also redirects and nested
   playlists, is checked at connect time as now (decisions 3 and 24), and Go relays bytes it doesn't look into.
   HTTPS goes through `CONNECT`, so TLS stays between ffmpeg and the source. Checked on 17 December with ffmpeg 9.1:
   playlist and segment requests of an HLS source go through the proxy.
   - ffmpeg finds the proxy in its environment (`http_proxy`), not in its arguments, which other users on the host
     can read. The environment holds nothing else but `PATH`, so no `no_proxy` lets a request past it.
   - The proxy accepts only its own captures: a random password per capture, asked for with a `407` challenge.
     ffmpeg sends it after the challenge, for plain requests, `CONNECT` and every HLS request (checked).
   - **The protocol whitelist has a gap** (Codex's review of step 1, checked on 17 December): ffmpeg's HLS demuxer
     takes any segment URL whose protocol starts with `http`, so also `httpproxy://host:port/`, which connects to
     that address directly and sends it a `CONNECT`, past the proxy. Only an HTTP proxy there would answer, so its
     reach is small, but it breaks "always refused". An `http://` source therefore gets `-protocol_whitelist
     http,tcp`: every request goes to our proxy, and `httpproxy` isn't allowed (a redirect to HTTPS then fails). An
     `https://` source needs `https,tls,httpproxy` as well, and with them the gap. **It stays a stated limit** (owner,
     17 December 2026): the proxy stays for everything it does cover, and the gap isn't chased with an FFmpeg patch
     or network rules. Step 4 writes it into spec §8.2 and the guide. The proxy costs next to nothing: it relayed a
     stream at 37 Gbit/s on a Mac, about 0.1 % of a core for a 10 Mbit/s recording.
   - Decision 24 on ffmpeg's side: `-max_redirects 5`, `-rw_timeout` for stalls, and ffmpeg's stderr is redacted
     before it reaches a log, an error or an event (no token, playlist address or media URL in a log).
2. **One ffmpeg process per run, Go supervises it.** It writes the run's fMP4 segments and playlist as today (`-f hls
   -hls_segment_type fmp4 -hls_segment_options use_editlist=0`, decision 28). Go reads ffmpeg's playlist and
   `-progress pipe:1`, commits segments to `run.json` and restarts ffmpeg after an error, with backoff, and with a
   fresh URL from the playlist. ffmpeg's own reconnects stay short (or off), so an interruption is a run boundary Go
   sees and can count as a gap.
3. **One connection to the source.** No separate ffprobe of the remote URL: ffmpeg probes the stream it records
   (decision 13's connection limit). Track selection (spec §6.2) stays as it is, applied to what ffmpeg reports.
4. **Format changes stay a run boundary** (spec §6.3, decisions 22 and 27). The guarantee stays; who detects the
   change, and who cuts there, moves to ffmpeg. Tried on 17 December with ffmpeg 9.1, on MPEG-TS that changes from
   320×180 to 640×360 and from stereo to 5.1 AAC:
   - With `-c copy`, ffmpeg's fMP4 HLS output keeps one init segment across a change: the pictures after it are
     640×360 under a 320×180 init, and the 5.1 audio after a stereo init comes out as errors. ffmpeg alone doesn't
     make the run boundary.
   - Video changes show without decoding: `-bsf:v extract_extradata` on a second output `-f framecrc` reports a
     checksum of the parameter sets at every keyframe, and it changes exactly at the switch. Go compares strings.
   - Audio changes give no such signal with `-c copy`; only decoding the audio (cheap) does, as a log line. Open.
   - Cutting there: ffmpeg's segment muxer cuts the stream into pieces at every keyframe (`-f segment
     -segment_time 0.01`), each starting with its keyframe. Go groups the pieces into runs by the checksums, and one
     ffmpeg per run writes fMP4 from them. Two ffmpeg stages, no media in Go. Prototyped on 17 December
     ([`research/2026-12-17-format-changes.md`](../research/2026-12-17-format-changes.md)): Go tells pieces apart by
     comparing ffprobe's answer for each; picture changes split cleanly, an audio change one picture group late, as
     the spec accepts today. **Decided: two stages** (owner, 17 December 2026), not one ffmpeg with a looser spec:
     with one ffmpeg, an AAC channel change makes all audio after it undecodable until the run ends (measured both
     ways, stereo and 5.1; AC-3 decoded fine, on AVPlayer untested).
5. **Packed AAC goes to ffmpeg's HLS demuxer** (supersedes decision 38): it reads the ID3 timestamps itself. Codex
   checked it with ffprobe 9.1: correct for normal segments, wrong first timestamp for very short ones unless
   `-seg_format_options` probes less. Decision 38's cases become acceptance tests.
6. **The finished file stays one MP4 with a byte-range index** (decision 4; M0: ffmpeg's `single_file` HLS output
   can't be seeked in VLC). ffprobe reads it instead of `internal/mp4`, for counts, durations and the fragment
   offsets of the index alike (steps 5 and 6, as built).
7. **The old path stays until the new one has passed the same tests,** then it is deleted. Recordings made before
   keep working; nothing has to be made again.
8. **ffmpeg 9.1 is the oldest supported** (owner, 17 December 2026; it was 6.1, then briefly 7.1.1). The image
   is Debian forky with its ffmpeg 9.1, and CI runs the tests with the same one (decision 43). A minimum is
   simpler than asking ffmpeg what it can do, and older ones behave differently in ways the tests found: 8.0.1
   lists a programme's streams twice and fails byte-range HLS through the egress proxy. The recorder checks the
   version at start. FFmpeg 9 also checks HTTPS certificates by default; the egress proxy stays anyway (step 4).

## Steps

Each step is one pull request, with tests, the review round and its own decision in `decisions.md` where it changes
one.

1. **Egress proxy for ffmpeg.** `internal/egress` gets a proxy (HTTP forward and `CONNECT`) on `127.0.0.1`, per
   capture credentials, the same policy as the client. Tests with the existing fake servers and with ffmpeg itself.
2. **Format changes with ffmpeg** (before any source goes the new way, so none loses the guarantee). The two stages
   of decision 4, still fed by Go's source through a pipe as now; step 3 then only changes where stage A reads from.
   - **Stage A** (`ffmpeg.Cut`): ffmpeg reads the MPEG-TS from its pipe and writes pieces with `-c copy -f segment
     -segment_format mpegts` and a CSV list into `runs/cut/`, which Go reads as it grows. With video it cuts at
     every keyframe (`-segment_time 0.01`); without, every second (radio, where every audio frame is a keyframe).
   - **Go** probes each finished piece with ffprobe (a local file). The fingerprint is, per track the run copies,
     codec, profile, size, sample rate, channel layout and a hash of the decoder configuration, plus the list of the
     programme's PIDs. Converted and skipped tracks don't count (as `Splitter.Settle` does now). Another fingerprint
     ends the run and starts the next with that piece. Whether the tracks have shown their format (silent audio,
     spec §6.2) is read from the same answers instead of the splitter.
   - **Stage B**: one ffmpeg per run as now; Go copies whole pieces into its stdin and deletes each once written.
   - fMP4 HLS segments (with `EXT-X-MAP`) keep their path; they already come with their init.
   - Tests: the recorder's fixtures (resolution change, stereo to 5.1, an added Dolby track, a new PMT, radio,
     silent audio), then `internal/mpegts`'s splitter and `mediatime` go.

   **As built** (PR 32). What changed against the design above:
   - Go probes the start of each connection first and gives stage A the PIDs to keep (`-map 0:i:PID`): the
     audio and video of the programme with the first video, or else the first audio, that have shown their format.
     It waits for them as a run did (all of them, or the video and 3 s, or 10 s), and probes again at twice the
     size while a format is missing. ffmpeg can't write a track whose format it doesn't know ("sample rate not set"),
     so a track that is silent then is left out. If it becomes audible after the run's ffmpeg has started, that
     ends the run, and stage A starts again to have it.
   - Stage A looks at no more of the stream than that probe did (`-probesize`): with ffmpeg's 5 s, a codec
     change on the same PID soon after the start (AAC to MP2) labelled the whole start with the new codec, and the
     sound before it couldn't be decoded. It still can within the probed part, about a second at live speed.
   - Stage A keeps each stream's codec from when it started. After a codec change on the same PID (MP2 to AAC,
     H.264 to HEVC) its pieces hold the new media labelled with the old codec: ffprobe finds packets but no format.
     Go then starts stage A again; what it still had is lost, and the gap before the next run is unknown.
     Packets without a format aren't always a change: LATM sound (AAC as DVB broadcasts it) tells its format only
     every so many frames, and a short piece may hold none of them. Go holds such a piece back, and the ones after
     it, until later pieces show each format it lacked, and then hands them on in order as any other piece: a
     format change or an HLS hole among them still counts. Two LATM tracks may take turns lacking theirs. Only
     after two pieces and 2 s of held media (`maxDoubt`) does a codec count as changed; a piece ffprobe can't read
     shows nothing. Before, a public LATM channel lost 28 s in 15 minutes this way, without a warning.
   - A stream Go's probe didn't have shows in stage A's log: in its list of the input's streams (ffmpeg's own probe
     may reach further), or later as "New audio stream". Go then lets stage A finish and starts it again with the
     next chunk; the gap is unknown.
   - Pieces' times start at zero (no `-copyts`), so a run's start is the connection's start plus the piece's.
     ffmpeg's default closes timestamp jumps of more than 10 s. A smaller threshold also closed a gap in one track
     and moved the sound after it ahead of the pictures for good.
   - H.264's decoder configuration counts whole: ffprobe hashes SPS and PPS together, and a new SPS (another
     aspect ratio) needs a new init segment. A PPS-only change makes a needless run.
   - Stage A has to finish a piece every 30 s (`keyframeTime`), or the connection ends. Go hands on 16 pieces per
     tick at most, and at most 15 s of them when stage A ends.
   - With separate HLS audio, the splitter stays until step 4: the audio has the source's timestamps, which pieces
     starting at zero don't match. So the splitter and `mediatime` go in step 4, not here.
   - A run's media is pieces: it is ready once a piece shows every track's format, or the video's and 3 s.
3. **MPEG-TS over HTTP stays read by Go** (changed 17 December, after the HLS spike,
   [`research/2026-12-17-hls-with-ffmpeg.md`](../research/2026-12-17-hls-with-ffmpeg.md)). Go has to look at the first
   bytes to tell MPEG-TS from HLS, and some providers count connections, so it can't hang up and let ffmpeg connect
   again. It pipes the bytes into stage A as in step 2; what it does with them is transport only. This step is left
   with dropping Go's packet sync (ffmpeg resyncs by itself) once step 4 no longer needs `internal/mpegts`, and
   ffmpeg's options of decision 24 for stage A's input, if any apply to a pipe.

   **Kept** (17 December 2026, after step 6; Codex's review of PR 33 had it as open): Go's packet sync in
   `source/ts.go` (about 60 lines) stays. It's transport, not media: Go has to find packets anyway to tell
   MPEG-TS from HLS at the start, and the same code notices when a relay goes over to an error page in the middle
   of a stream (`not_media` after 1 MB without packets). Stage A would only stall, and the recording would end
   30 s later as `source_unavailable`, with the wrong reason. Nothing in it reads what the packets carry.
4. **HLS with ffmpeg reading it**, muxed and with separate audio (TS, fMP4, packed AAC). Stage A gets the master
   URL through the egress proxy and `-map 0:p:N:u`: ffmpeg makes a programme of each variant, with its audio
   renditions, and fetches only the chosen one's segments (after one probe segment of each). Go picks N by
   `sources.max_height` from the master's text, which it reads anyway to know it's HLS. ffmpeg lines separate audio
   up itself. What changes and goes into the spec:
   - gaps inside a connection show only as ffmpeg's "skipping" log lines, not in the piece times (stage A closes
     time jumps); they count as unknown and are measured on our clock, unless counting the lines turns out exact
     enough;
   - runs of HLS sources are undated (ffmpeg doesn't hand on program date-time), so the window ends by our clock;
   - the whitelist gap of decision 1 goes into spec §8.2 and the guide;
   - then `internal/hls` shrinks to reading a master's variants, and `source/hls.go`, `source/track.go`,
     `source/packed.go`, `mpegts/writer.go`, with the format changes of step 2 `internal/mpegts`'s splitter and
     `mediatime` go.

   **As built** (PR 33). What changed against the design above:
   - Go doesn't hand ffmpeg the provider's master with `-map 0:p:N:u`. It loads the master and the chosen media
     playlists once (to know it's HLS, to pick, and to refuse encrypted ones), then hands ffmpeg a master of its own
     with only the chosen variant and its audio rendition, at the addresses they answered at. So ffmpeg loads no
     probe segments of the other variants, and a pinned variant (the one recorded before a reconnect) stays pinned.
   - The egress proxy serves that master, only to the process it was granted to, at
     `http://playlist.fibre-recorder.invalid/master.m3u8` (an addition to decision 1). ffmpeg asks for it with
     `:80` in the address.
   - **The proxy is a gateway, not a relay** (after Codex's review of PR 33, supersedes the `CONNECT` part of
     decision 1 and its stated limit). ffmpeg 6.1 and 7.1 (Debian trixie's, the image's) don't check HTTPS
     certificates by default, and their HLS reader doesn't pass `-tls_verify` on to nested requests; behind
     `CONNECT` the proxy also couldn't apply decision 24's size caps, the five-redirect limit or the header rules
     on redirects, and the channel's User-Agent and Referer had to go into ffmpeg's arguments. So ffmpeg now speaks
     plain HTTP to the proxy only, and never sees a source's address: every address in the playlists it gets is the
     proxy's, `http://fetch.fibre-recorder.invalid/<n>.<ext>`, a number that stands for the source's address in
     the grant (the extension is the source's, for ffmpeg's checks). The proxy makes each request with
     `Client.Fetch`: the policy, verified TLS, redirects, size caps (2 MB a playlist, 100 MB a segment), the
     channel's headers. It rewrites every playlist it hands on: the addresses after `#EXT-X-STREAM-INF` and of
     `URI` attributes of rendition and I-frame tags are playlists, everything else is media. Byte ranges go through.
     Anything else ffmpeg asks for (another host, `CONNECT`, an unknown number) is refused, so an address the
     rewrite misses fails closed. The whitelist gap is gone with it.
   - Stage A reads the URL with `-protocol_whitelist http,tcp`, `-rw_timeout 15 s`, `-map 0:u` and
     `-allowed_segment_extensions ALL -extension_picky 0` (providers name segments `.seg` or not at all; hence a
     minimum, decision 8). Pieces every 0.5 s: every HLS segment starts with a keyframe anyway. ffmpeg's log is redacted to `scheme://host` per address before it's kept; an
     address there ends at white space, since a quote may be part of it.
   - ffmpeg starts three segments from the live edge. The source adds up their durations, and a run starts that
     long before the playlist came. Runs are undated: the window ends by our clock.
   - Gaps: a segment that can't be loaded is "skipping" in ffmpeg's log, and the hole stays in the piece times when
     it's under 10 s (ffmpeg closes longer jumps). Go counts a jump of more than 0.5 s between pieces as a known gap
     and starts a new run there. A longer hole isn't seen as a gap: the media after it is placed early, and what's
     missing shows at the end of the window. The "skipping" lines aren't counted.
   - When stage A ends by itself (the playlist ended, or ffmpeg gave up), that's the source's fault: Go reconnects
     with backoff, and the next connection reloads the channel list first. A restart of stage A for a new stream
     or a codec change reconnects too, after the same wait, since the source has handed the stream over.
   - Separate audio: ffmpeg starts each rendition three segments back on its own and keeps the source's
     timestamps, so a run may begin with a few seconds of sound before the first picture (4 s in the test). Sound
     and picture stay together.
   - Stage B has one input, MPEG-TS from stage A; an ffmpeg process has one pipe or none. `internal/mpegts`, `internal/mediatime`, the HLS client,
     `source/track.go` and `source/packed.go` are gone; `internal/hls` keeps reading playlists (for the source's
     choice, and ffmpeg's own segment lists) without dates, sequence numbers or gaps. About 2,900 lines fewer.
5. **Finalize without our MP4 reader, part 1:** validation (tracks, counts, durations) with ffprobe, counts taken
   at capture time where ffmpeg reports them.
6. **Finalize without our MP4 reader, part 2:** the byte-range index from a tool (decision 6), checked on AVPlayer and
   VLC as in M0. Then `internal/mp4` goes.

   **As built, steps 5 and 6 together** (PR 34). ffprobe is the tool for both, and no new one is needed:
   - `ffprobe -show_entries packet=stream_index,dts,duration,size,pos` lists every sample of a file made by Join,
     with its decode time and where it lies. The samples of one fragment lie one after the other in its `mdat`,
     and its `moof` lies between them and the last fragment's, so a gap in the positions is a fragment boundary,
     and a fragment begins where the last one's samples end. Samples without the lead track are the rest of the
     last fragment's sound, as the MP4 reader had it. ffprobe hands samples over by time, not by place, and even
     with `-interleaved_read 0` the first picture of a fragment may come before the last sound of the one before:
     Go puts them in order within 16,384 of them, and fails otherwise.
   - The numbers ffprobe doesn't give are where the init section ends (the first gap also holds the first `moof`)
     and where the last fragment ends (an `mfra` box for seeking follows it). Go reads the sizes of the first two
     boxes (`ftyp`, `moov`) and the last 16 bytes (`mfro`, which tells the `mfra`'s size). ffprobe's trace log has
     them too, but a debug log isn't an interface.
   - **Damage** (from Codex's review of PR 34): ffprobe ends well after damaged media. A file one byte short
     lists the same packets, a `moof` overwritten with `free` loses its fragment's samples without a word. So the
     samples of each part must reach exactly to its end: the joined file up to the `mfra`, each segment of a run
     up to its end (each segment is one `moof` and its `mdat`). A part without samples, a sample past its end,
     a packet flagged damaged, a fragment that doesn't start with a keyframe, or anything ffprobe writes to its
     error log fails. Each segment is read only if it has the size the run's manifest says, and only as far.
   - A run is measured the same way: Go pipes its init section and segments to ffprobe, one file after the other,
     which gives its sample count and where its last sample ends (the run's length for Join).
   - Before `internal/mp4` went, a test compared both on every codec mix of `TestJoin` (H.264/AAC, AC-3, HEVC
     with E-AC-3, MPEG-2 with MP2, radio, without sound), with 13 s + 7 s and 90 s + 45 s runs: the init size, the
     sample count, the end and every fragment's offset, size, start and duration were the same to the nanosecond.
     So the index is byte for byte what it was, and M0's results on AVPlayer and VLC still hold: the file doesn't
     change at all.
   - The validation is as before: tracks from the init section, no sample missing, the length within 2 % or 1 s.
     A damaged file (a fragment cut off, a time shifted) is still refused.
   - For a 4 h recording ffprobe writes about a million lines, which Go reads as they come. Go keeps the reorder
     window and the fragments; ffprobe itself needs about 45 MiB for 4 h and 55 MiB for 12 h (Codex measured).
     Finalize reads the media twice more than before: each run before the join, the file after it.
     `internal/mp4` (433 lines and its fuzz tests) is gone.
   - Open: the index's segment durations come from decode times, as before. With B-frames whose reorder depth
     changes at a keyframe (Codex's test: 720 ms), a segment's duration can differ from its presentation time by
     more than a frame, which Apple's HLS authoring spec doesn't allow. And a file that fails the check fails
     again at every retry.

## Open

- RTP and UDP multicast sources aren't supported today. When they come, they are ffmpeg inputs too (`udp://`,
  `rtp://`), with a source policy of their own that's off by default.
- From Codex's review of PR 33, not done yet: a same-format discontinuity (an ad break with the same codec
  settings) no longer starts a run, since ffmpeg keeps the timestamps going and the format doesn't change; short
  packed AAC segments may lose the time between them with ffmpeg's default segment probing; a variant with audio
  of its own and a separate default rendition records both; a finished playlist (`EXT-X-ENDLIST`) is recorded
  again after each reconnect; Go still finds MPEG-TS packets itself (step 3's rest); `internal/hls` still works
  out byte ranges nothing uses.
- Step 4 made HLS looser than the old client: a restart starts three segments back instead of at the next sequence
  number (what was recorded before may come twice, in another run), and holes over 10 s aren't counted as gaps.
  Counting ffmpeg's "skipping" lines, or `-live_start_index` from what was recorded, could win some of that back.
- Smaller things Codex saw outside the media code (scheduler persistence, mDNS, config reflection) aren't part of
  this plan.
