# Fibre Recorder — architecture and complexity review

**Yes, Fibre Recorder does too much media processing in Go.** The most substantial opportunity is the entire input pipeline, followed by MP4 inspection and HLS playlist generation.

The existing design is understandable. Several difficult problems were deliberately solved in Go after testing FFmpeg. The owner's principle of 16 December changes the architectural answer, however. Those problems should become requirements for the media tools we use.

I would target **roughly 3,500–4,000 lines of existing Go removed**, representing around a quarter of the production server. Some replacement orchestration will be necessary. The net reduction depends especially on how strictly the existing playback and recovery guarantees must be preserved.

There are three important qualifications.

- **FFmpeg can take over most of the media work immediately.** MPEG-TS demultiplexing, HLS downloading, packed AAC, timestamp handling, track mapping, remuxing and segmentation are all within its capabilities.
- **The stock FFmpeg CLI cannot reproduce every existing guarantee.** The difficult cases are network isolation, changing formats during a continuous recording, exact HLS resume and the combination of a VLC-seekable MP4 with a byte-range HLS index.
- **RTP/UDP recording is absent from this checkout.** The current implementation explicitly accepts only HTTP and HTTPS sources. Multicast is used for Bonjour discovery. I cover RTP/UDP below as a prospective addition.

I reviewed commit `ccbf50b`, including the production packages, relevant tests, design specification, implementation plans, decision log and M0 device research. I also checked the installed FFmpeg 9.1 options and ran synthetic, in-memory media experiments. I did not change any files, and the working tree remains clean.

---

## 1. Where the complexity is

I counted 15,812 lines of non-test Go under `internal/`, excluding `internal/testutil`. Including the fixture helpers and executable gives 16,666 lines.

| Package | Lines | What it does | Target |
|---|---:|---|---|
| `internal/source` | 1,573 | TS reading, HLS downloading, variant selection, audio synchronization, packed AAC | **Replace** |
| `internal/mpegts` | 714 | TS packets, PAT, PMT, codec changes, keyframes, TS writing | **Remove** |
| `internal/hls` | 335 | Master and media playlist parsing | **Replace** |
| `internal/mediatime` | 68 | PES timestamps, MP4 timestamps, wraparound | **Remove** |
| `internal/mp4` | 433 | MP4 boxes, tracks, fragments, sample counts, durations | **Replace** |
| `internal/ffmpeg` | 748 | Process control, queues, probing, mapping, joining, thumbnails | **Simplify** |
| `internal/recorder` | 1,404 | Capture state, media routing, retries, manifests, live playlist | **Simplify substantially** |
| `internal/finalize` | 609 | Joining, validation, indexing, storage transactions | **Simplify** |
| `internal/egress` | 573 | Outbound HTTP and address restrictions | **Keep network policy** |
| `internal/playback` | 342 | Playback sessions and file access | **Keep** |

The first five packages alone contain **3,123 lines** that would largely disappear under the owner's principle.

The real saving extends into the surrounding packages. Much of the complexity in `recorder` and `ffmpeg` exists because Go currently sits between the provider and FFmpeg.

---

## 2. Target architecture

I would establish the following boundary.

```text
                    Fibre Recorder (Go)
 ┌─────────────────────────────────────────────────────┐
 │ API · authentication · configuration · discovery   │
 │                                                     │
 │ M3U/XMLTV library · scheduling · conflict handling  │
 │                                                     │
 │ Recording supervisor                               │
 │   Resolve source and recording policy              │
 │   Start, monitor, stop and restart media processes │
 │   Record events and outcomes                       │
 │   Commit files and recover after crashes           │
 └───────────────┬───────────────────┬─────────────────┘
                 │                   │
          Capture worker       Finalization worker
                 │                   │
       FFmpeg / libavformat    FFmpeg / ffprobe
       Source demuxing         Remux and validate
       Track extraction        Package and index
       Timestamp handling      Generate thumbnail
       fMP4 HLS output
                 │                   │
                 └─────────┬─────────┘
                           ▼
                   Recording storage
                           │
                 Go HTTP file serving
```

The architectural rule should be simple.

> Go may know that a recording has a video track, a duration, a gap and a file. It should never need to know where a PES header, SPS, ADTS frame, `moof` or `trun` begins.

Go can apply product policy to structured information reported by media tools. It can select a configured quality, decide whether to restart a process, compare format fingerprints and determine whether a recording is partial.

It should receive that information through FFprobe JSON, FFmpeg progress output or a structured interface from a media worker.

I would use stock FFmpeg executables wherever possible. Where their command-line interface is insufficient, I would first investigate the corresponding FFmpeg libraries in a separately packaged process. An existing open-source packager or pipeline framework is the next option.

I would avoid creating another bespoke media implementation in a different programming language. That would move the maintenance burden elsewhere.

---

# 3. Input and capture

## 3.1 MPEG-TS over HTTP

**Recommendation — replace the Go input pipeline.**

### Current implementation

Relevant files include:

| File | Lines |
|---|---:|
| `internal/source/source.go` | 228 |
| `internal/source/body.go` | 132 |
| `internal/source/ts.go` | 111 |
| `internal/mpegts/mpegts.go` | 196 |
| `internal/mpegts/splitter.go` | 417 |

Some of these are shared with HLS.

Go opens the stream, looks at its initial bytes, finds MPEG-TS packet boundaries, reconstructs the programme tables, identifies streams, waits for a keyframe and collects enough data for FFprobe.

It then starts FFmpeg and feeds the same bytes through a pipe.

That duplicates a significant portion of FFmpeg's MPEG-TS demuxer.

### FFmpeg replacement

For a known MPEG-TS HTTP source, the basic capture would look like this:

```bash
ffmpeg -hide_banner -nostdin -nostats -loglevel warning \
  -progress pipe:1 \
  -rw_timeout 15000000 \
  -reconnect 1 \
  -reconnect_streamed 1 \
  -reconnect_at_eof 1 \
  -reconnect_on_network_error 1 \
  -reconnect_on_http_error 429,5xx \
  -reconnect_delay_max 5 \
  -f mpegts -i "$STREAM_URL" \
  -map 0:v:0 -map '0:a?' \
  -c copy \
  -f hls -hls_time 6 -hls_list_size 0 \
  -hls_segment_type fmp4 \
  -hls_segment_options use_editlist=0 \
  -hls_flags independent_segments+temp_file \
  -hls_fmp4_init_filename init.mp4 \
  -hls_segment_filename 'seg-%05d.m4s' \
  run.m3u8
```

This is an illustrative command for compatible tracks. Production commands would use the explicit track mapping described below, and network access must be constrained before accepting arbitrary provider URLs.

FFmpeg already has:

- MPEG-TS synchronization and resynchronization.
- PAT/PMT handling and programme identification.
- Elementary stream detection.
- Timestamp reconstruction.
- Keyframe detection.
- HTTP reconnect handling.
- Fragmented MP4 and HLS output.

Its MPEG-TS demuxer also supports `-scan_all_pmts` and `-merge_pmt_versions`. The latter can help when a provider changes PIDs for existing streams.

See the [FFmpeg protocol options](https://ffmpeg.org/ffmpeg-protocols.html) and [demuxer options](https://ffmpeg.org/ffmpeg-formats.html).

### What changes

| Concern | Consequence |
|---|---|
| HTTP disconnects | FFmpeg can reconnect, but a transparent reconnect may conceal an interruption from Go. |
| Expiring URLs | FFmpeg retries the URL it was given. Go must retain responsibility for obtaining a new one. |
| Diagnostics | FFmpeg's process exit and stderr provide less structured information than the current Go errors. |
| Provider connection limits | A separate FFprobe invocation can open another connection. Avoid probing the remote source independently by default. |
| Format changes | A running FFmpeg instance does not automatically produce a new recording run with a fresh track configuration. |
| Memory | Removes several layers of Go buffering and copying. FFmpeg still needs bounded input and muxing buffers. |

**My recommendation:** let FFmpeg own the transport stream. Keep one supervised process per run and give Go authority to restart it.

For the initial implementation, I would actually favour short, bounded internal retries or no internal reconnect for continuous TS. A process exit gives the supervisor a clear run boundary, allows URL refresh and makes the interruption observable. Enable additional transparent retries once their behaviour is measured.

This supersedes the media-processing part of decisions 11, 26 and 27.

---

## 3.2 HLS downloading, parsing and variant selection

**Recommendation — replace the custom HLS client. Retain the quality policy.**

### Current implementation

| File | Lines | Responsibility |
|---|---:|---|
| `internal/hls/hls.go` | 335 | Playlist grammar, attributes, ranges, dates and maps |
| `internal/source/hls.go` | 433 | Variants, audio renditions, synchronization |
| `internal/source/track.go` | 454 | Polling, retries, gaps, resuming, downloading |
| `internal/source/body.go` | 132 | Network reads and stalls, shared with TS |

This is essentially an HLS client implementation.

It handles particularly difficult cases, including independently numbered audio and video playlists, changing signed URLs, variant pinning, playlist renumbering and discontinuities.

### FFmpeg replacement

For a selected HLS input, use FFmpeg's native HLS demuxer:

```bash
ffmpeg -hide_banner -nostdin -nostats \
  -progress pipe:1 \
  -rw_timeout 15000000 \
  -live_start_index -3 \
  -http_persistent 1 \
  -http_multiple 0 \
  -seg_max_retry 2 \
  -f hls -i "$HLS_URL" \
  -map 0:0 -map '0:1?' \
  -c copy \
  -f hls -hls_time 6 -hls_list_size 0 \
  -hls_segment_type fmp4 \
  -hls_segment_options use_editlist=0 \
  -hls_flags independent_segments+temp_file \
  -hls_segment_filename 'seg-%05d.m4s' \
  run.m3u8
```

Stream numbers are illustrative. They should come from a selected programme or a verified stream description.

I would avoid `-reconnect_at_eof 1` for HLS. EOF is an expected event when reading an individual segment or complete playlist.

FFmpeg supports native HLS playlist loading, TS and fMP4 segments, byte ranges, initialization sections, separate renditions and packed audio. The installed FFmpeg also exposes `-max_reload`, `-m3u8_hold_counters` and `-seg_format_options`. See the [HLS demuxer implementation](https://github.com/FFmpeg/FFmpeg/blob/master/libavformat/hls.c).

### The important exceptions

FFmpeg's HLS implementation does not expose a complete recording-oriented interface for all the current behaviour.

| Current guarantee | FFmpeg CLI equivalent |
|---|---|
| Join three segments behind the edge | `-live_start_index -3` |
| Fetch separate audio and video | Native HLS demuxer |
| Retry a segment three times in total | `-seg_max_retry 2` approximates this |
| Follow byte ranges and initialization sections | Native HLS demuxer |
| Choose highest bandwidth under `max_height` | Requires selection policy |
| Pin a variant by attributes after URL changes | Requires selection and restart policy |
| Resume at the next exact sequence across processes | No equivalent durable checkpoint option |
| Reconcile renumbering with programme date-time | No equivalent CLI guarantee |
| Record skipped segment durations as structured events | No equivalent CLI event interface |
| Reject all encrypted HLS consistently | Requires explicit input policy |

`-http_multiple 0` reduces opportunistic parallel fetching. It does not guarantee that only one provider connection will ever be used, particularly with master playlists and separate audio.

A further problem is that FFmpeg may inspect several variants before stream mapping takes effect. Mapping the desired programme does not guarantee the provider sees requests for that variant alone.

### How to handle the exceptions

For straightforward sources, use FFmpeg directly.

For sources that require precise rendition selection or playlist checkpoints, use an existing HLS library inside the media worker. One candidate is the open-source [m3u8 library](https://github.com/globocom/m3u8), which supports parsing and generating playlists, including ranges, maps, gaps and discontinuities.

The worker can expose a reduced master playlist containing the selected rendition and its associated audio. FFmpeg continues to own the actual media.

I would retain Go's configuration of `sources.max_height`, with its existing value of 1080 by default. The media worker reports available renditions and enforces the selection.

**Decision 26 still contains valuable requirements.** Its choice to implement the entire client in Go is the part I would reverse.

---

## 3.3 Packed AAC and the custom MPEG-TS writer

**Recommendation — remove both completely. This is the clearest example of media work that should leave Go.**

### Current implementation

- `internal/source/packed.go` — 215 lines.
- `internal/mpegts/writer.go` — 101 lines.
- Related logic in `source/track.go`, `source/hls.go` and `mediatime`.

Go currently:

1. Parses ID3 tags and private frames.
2. Extracts Apple's 33-bit MPEG timestamp.
3. Parses ADTS headers.
4. Calculates frame durations and timestamps.
5. Generates PAT and PMT tables.
6. Builds PES headers.
7. Writes MPEG-TS packets and continuity counters.
8. Feeds the resulting TS into FFmpeg.

This was added on 16 December in decision 38, following failures on real NAS recordings.

### Why the original reasoning is only partly applicable

The decision correctly established that feeding packed AAC directly into FFmpeg with `-f aac` loses the HLS timestamp.

FFmpeg has separate logic for this inside **its HLS demuxer**. It explicitly recognizes `com.apple.streaming.transportStreamTimestamp` and uses it to timestamp packed audio.

That code is visible in [FFmpeg's HLS implementation](https://github.com/FFmpeg/FFmpeg/blob/master/libavformat/hls.c).

### What I verified locally

I generated synthetic AAC segments with Apple-style ID3 timestamps and supplied them to FFprobe through in-memory file descriptors.

| Experiment | FFprobe 9.1 result |
|---|---|
| Raw AAC input stamped at 12 seconds | Starts at 0 seconds |
| HLS input with segments stamped at 12 and 18 seconds | Starts at 12 and 18 seconds |
| HLS input with a missing second timestamp | Continues from the previous segment's end |
| Very short 0.512-second segments stamped at 12 and 15 seconds | Default probing incorrectly started the first at 15 seconds |
| Same short segments with reduced segment probing | Correctly started at 12 and 15 seconds |

For the last experiment, this option corrected the synthetic fixture:

```bash
-seg_format_options probesize=2048:analyzeduration=100000
```

That is a useful regression case. I would not adopt those small probing limits universally without testing real streams.

### Replacement

Feed FFmpeg the HLS playlist, including its audio rendition, and let its HLS demuxer interpret the timestamps.

For copied AAC that still needs conversion from ADTS framing:

```bash
-c:a copy -bsf:a aac_adtstoasc
```

Apply the filter only to appropriate streams.

The custom TS writer then has no purpose.

### Remaining risks

The current implementation has explicit rules for missing tags, truncated frames and timestamp rollover. FFmpeg's behaviour needs to be tested against those rules. The existing Go implementation itself documents unresolved rollover issues in decision 38.

Keep these tests as acceptance requirements:

- `TestSeparatePackedAudioAcrossTheWrap`
- `TestSeparatePackedAudioWithoutATimestamp`
- `TestLiveHLSWithSeparateAudio`
- `TestPackedAACCutShort`
- The short-segment case above.

**Estimated removal: 316 lines directly, with further savings in synchronization code.**

---

## 3.4 Detecting format changes during a recording

**Recommendation — replace the Go implementation, but treat this as the principal technical investigation.**

This is where a simple switch to `ffmpeg -i URL` becomes insufficient.

### Current implementation

`internal/mpegts/splitter.go`, 417 lines, together with `mpegts.go` and parts of `recorder/capture.go` and `recorder/run.go`, detects:

- Programme table changes.
- Added and removed tracks.
- Changes to H.264 and HEVC configuration.
- MPEG-2 resolution changes.
- AAC and Dolby audio configuration changes.
- The appearance of previously silent tracks.
- The next keyframe at which a new run may start.

It can finish one FFmpeg process and start another while retaining the same source connection.

Decisions 22 and 27 and specification §6.3 explicitly require this.

### What stock FFmpeg can do

Useful options include:

```bash
-scan_all_pmts 1
-merge_pmt_versions 1
```

FFmpeg also provides codec parsers and bitstream filters such as `extract_extradata`.

For fixed-format streams, its segmentation muxers already wait for suitable keyframes.

### What it cannot guarantee

The running CLI establishes its stream mappings and output tracks when the command starts.

A new audio stream appearing seven minutes later does not automatically cause it to create a fresh output initialization section and start recording that track.

Likewise, a video configuration change can pass through stream copy without an error.

### What I verified locally

I generated a continuous MPEG-TS stream containing four seconds of 320×180 H.264 followed by four seconds of 640×360 H.264. I remuxed it using:

```bash
-xerror -c copy \
-movflags +empty_moov+default_base_moof+frag_keyframe+delay_moov \
-use_editlist 0
```

The result was:

| Measurement | Result |
|---|---|
| FFmpeg exit | Successful |
| Input packets | 200 |
| Output packets | 200 |
| MP4 stream dimensions | 320×180 |
| Decoded frame dimensions | Both 320×180 and 640×360 |

This demonstrates why checking only exit status, packet count and initial stream metadata is inadequate for this requirement.

### Target implementation

There are two possible levels of completeness.

**Simpler implementation:** use FFmpeg directly, periodically inspect completed output and restart on detected incompatibility. This may lose a segment, admit a changed format into the preceding run or miss an added track. It requires an explicit relaxation of the specification.

**Full implementation:** use a media worker built on FFmpeg's `libavformat` and `libavcodec`, or investigate a GStreamer pipeline with dynamic stream handling and `splitmuxsink`.

The worker must:

1. Maintain one input connection.
2. Use library-provided demuxing and codec information.
3. Detect relevant configuration transitions.
4. Wait for a suitable keyframe.
5. Close the current muxer and open the next one.
6. Report the new run and its track metadata to Go.

[FFmpeg's demuxing API](https://ffmpeg.org/doxygen/trunk/group__lavf__decoding.html) and its [bitstream filters](https://ffmpeg.org/ffmpeg-bitstream-filters.html) provide the underlying media functionality.

The second approach needs a prototype. I would not claim that an off-the-shelf command reproduces the existing splitter.

**Retain the guarantee from decision 27. Remove the Go codec implementation once its replacement has demonstrated equivalent behaviour.**

---

## 3.5 RTP and UDP multicast

**Recommendation — implement future support entirely through FFmpeg.**

This is currently outside the implemented recording protocols.

The relevant restrictions are:

- `internal/weburl/weburl.go` accepts only HTTP and HTTPS.
- `internal/egress/policy.go` blocks multicast destinations.
- `internal/source/source.go` opens HTTP responses.
- Decision 1 and specification §8.2 describe HTTP-based sources.

For MPEG-TS over UDP, a future input could use:

```bash
ffmpeg \
  -protocol_whitelist udp \
  -f mpegts \
  -i 'udp://239.1.2.3:1234?localaddr=192.168.1.20&fifo_size=65536&overrun_nonfatal=1&timeout=15000000' \
  ...
```

For RTP carrying standard MPEG-TS:

```bash
ffmpeg \
  -protocol_whitelist rtp,udp \
  -i 'rtp://239.1.2.3:5004?localaddr=192.168.1.20&timeout=15000000' \
  ...
```

Some RTP streams need an SDP description, particularly when dynamic payload types are used.

FFmpeg supports multicast interface selection, receive buffers, source filtering and socket timeouts. Its [UDP and RTP protocol documentation](https://ffmpeg.org/ffmpeg-protocols.html) covers these options.

Go should configure allowable multicast groups, interfaces and ports, then supervise the process. It should contain no RTP depacketizer, jitter buffer or multicast media reader.

This requires a distinct, explicitly enabled source policy. Household multicast support should not silently weaken the existing HTTP protections.

---

# 4. Network access is the architectural constraint

## 4.1 Why decision 11 exists

**Recommendation — keep the egress policy and change how media tools access the network.**

The most consequential finding is that the current Go input pipeline was driven in large part by network security.

Decision 11 explicitly states that FFmpeg receives no network access. Decision 24 and specification §8.2 establish the requirements behind that choice.

`internal/egress/client.go` and `policy.go` implement:

- Address checks at connection time.
- DNS rebinding protection.
- Redirect checking.
- Restrictions on loopback, link-local, metadata and local interface addresses.
- Optional exclusion of private networks.
- Response size limits.
- URL redaction.
- Header handling across redirects.
- Separate connection pools for different network policies.

These are valuable server responsibilities.

### Why simply passing the URL is insufficient

FFmpeg supports options such as:

```bash
-protocol_whitelist http,https,tcp,tls
-user_agent 'Fibre Recorder'
-referer 'https://example.invalid/'
-rw_timeout 15000000
-tls_verify 1
```

It can also accept custom request headers and cookies.

However, protocol whitelisting restricts protocols. It does not implement the recorder's destination-address policy. Nested HLS requests and redirects introduce additional destinations.

There is also a confidentiality issue. The current logging code assumes FFmpeg is processing local files or pipes. Passing a real provider URL directly risks exposing it through:

- Process arguments.
- FFmpeg stderr.
- Error objects.
- Logs.
- Recording events, including `reconnected`.

The existing `ffmpeg` package retains stderr in a 4 KiB tail and includes it in errors. That requires attention before moving to network inputs.

See the [FFmpeg HTTP and TLS options](https://ffmpeg.org/ffmpeg-protocols.html).

### Recommended design

Keep the existing egress client for M3U and XMLTV.

For media capture, investigate these approaches in order.

| Approach | Advantages | Limitations |
|---|---|---|
| Constrained outbound proxy and isolated FFmpeg process | Uses stock FFmpeg, centralizes address policy | HTTPS and nested requests complicate enforcement and response caps |
| FFmpeg worker with controlled I/O callbacks | Can reuse the address and credential policy while delegating demuxing | Requires a separately maintained worker interface |
| Opaque HTTP relay for continuous TS | Simple transition, preserves current HTTP protections | Still copies bytes through Go and needs a separate HLS solution |

FFmpeg's [`AVFormatContext.io_open`](https://ffmpeg.org/doxygen/trunk/structAVFormatContext.html) exists specifically to let applications control how additional resources are opened. The HLS demuxer also uses this callback.

That is a particularly promising boundary for a full-fidelity worker.

**I would permit Go to enforce network policy and relay opaque bytes where necessary.** It should have no awareness of the media format being transported.

The address restrictions remain important even in trusted households. A playlist is remote input.

---

# 5. Track selection, timestamps and process supervision

## 5.1 Track probing and selection

**Recommendation — simplify, retaining deterministic product policy.**

The current implementation is already relatively close to the desired architecture.

- `internal/ffmpeg/probe.go` — 111 lines.
- `internal/ffmpeg/tracks.go` — 175 lines.
- `internal/recorder/run.go` — 242 lines, including sample collection and process initialization.

FFprobe already supplies the codec information. Go then chooses tracks and constructs arguments.

### Replacement

Use structured FFprobe information:

```bash
ffprobe -v error \
  -show_programs \
  -show_streams \
  -show_data_hash sha256 \
  -of json \
  "$INPUT"
```

For a known selection, generate explicit mappings:

```bash
-map 0:0 -map 0:1 -map 0:2 \
-c copy \
-c:a:1 aac -b:a:1 128k \
-tag:v:0 hvc1 \
-sn -dn
```

Here the second audio track is converted, and the video is assumed to be HEVC.

The current behaviour worth preserving is:

- Select one video stream from the chosen programme.
- Avoid attached pictures.
- Keep all appropriate audio tracks.
- Copy AAC, AC-3 and E-AC-3.
- Convert unsupported audio to AAC.
- Preserve the existing bitrate policy.
- Mark unsupported Apple video formats.
- Report skipped tracks.

Automatic FFmpeg selection is inadequate for this exact policy. In particular, it does not automatically retain all audio tracks or apply conditional conversion to individual tracks.

### Avoid the double-probe problem

The current recorder probes the same bytes it later hands to FFmpeg. That is a genuine advantage.

Launching:

```bash
ffprobe "$URL"
ffmpeg -i "$URL"
```

may establish two provider sessions, consume live content twice and return different stream layouts.

For restricted subscriptions, prefer:

- One media worker that probes and records through the same input context.
- A bounded, opaque input buffer shared with probing.
- A previously verified stream policy where appropriate, with validation of the resulting output.

Keep the mapping policy in Go if it operates exclusively on structured metadata. Remove the need for Go to collect and examine MPEG-TS packets.

### Small specification discrepancy

Specification §6.4 includes profile and level in the format fingerprint.

`recorder.SameFormat` compares `Format` and language. Profile and level are outside `Format`, and `TestSameFormat` explicitly expects a profile difference to be ignored.

The migration should establish the intended behavior. Decoder configuration hashes are probably the better authoritative comparison, but the spec and tests should agree.

---

## 5.2 Timestamps and audio/video synchronization

**Recommendation — remove `internal/mediatime` and delegate media clock calculations.**

The current 68-line package parses PTS values from MPEG-TS PES headers and obtains MP4 timestamps through the internal box reader.

Additional synchronization code in `source/hls.go` matches audio segments to video segments, handles rollover and attempts to preserve their relative timing.

Use a single FFmpeg HLS input wherever possible. A single demuxer context gives FFmpeg the opportunity to handle the original media timeline.

Relevant options include:

```bash
-copyts
-start_at_zero
-avoid_negative_ts make_zero
-dts_delta_threshold 10
-fflags +genpts
```

These are alternatives for different input conditions. They should not all be enabled indiscriminately.

In particular, FFmpeg's discontinuity correction for MPEG-TS and HLS is normally disabled by `-copyts`, apart from timestamp wrapping. See the [FFmpeg timestamp documentation](https://ffmpeg.org/ffmpeg.html).

The current `-copyts` and `-avoid_negative_ts make_zero` combination for two separately supplied inputs has a specific purpose. That purpose may disappear when FFmpeg receives the original HLS master.

Keep the current:

```bash
-hls_segment_options use_editlist=0
```

Decision 28 documents a real AVPlayer synchronization failure when edit lists were allowed. The underlying device behaviour remains relevant.

---

## 5.3 Reconnects, gaps, recording start and stop

**Recommendation — retain Go's scheduling and coverage decisions. Remove media inspection from them.**

`internal/recorder/capture.go` is 687 lines. Its main problem is that it combines several responsibilities:

- Network connection management.
- Media routing.
- MPEG-TS splitter control.
- Run creation.
- Process supervision.
- Clock handling.
- Disk monitoring.
- Gap calculation.
- Recording verdicts.
- Playlist publication.

The target supervisor should primarily observe process and storage events.

FFmpeg can provide machine-readable progress:

```bash
-progress pipe:1 -stats_period 1 -nostats
```

Go can monitor elapsed media time, process health, output growth and completed segments.

A useful division is:

| Responsibility | Owner |
|---|---|
| Segment fetching and packet timestamps | FFmpeg |
| Short transport retries | FFmpeg, bounded |
| Expired source refresh | Go |
| Process restart and exponential backoff | Go |
| Media discontinuity detection | Media worker |
| Recording window and guide changes | Go |
| Missing-media accounting | Go, using reported intervals |
| Disk reserve and stop requests | Go |
| `completed`, `partial`, `failed` | Go |

### Exact start and stop

The present implementation deliberately starts up to 30 seconds early and keeps that media. It also permits up to two minutes of HLS programme-date-time lag.

I would preserve these policies.

Using only:

```bash
-t 3600
```

would be incorrect for a recording whose end can change because the guide moves. Media time also differs from elapsed wall-clock time during outages.

The supervisor should retain an adjustable deadline, request graceful termination, wait for the media process to flush and escalate to a forced stop when necessary.

A direct URL input removes the current ability to stop by closing stdin. A replacement needs either a controlled FFmpeg command channel, graceful signal handling or a worker shutdown request.

Stream copying also cannot guarantee arbitrary frame-accurate cuts. Achieving that requires decoding and potentially re-encoding boundary frames. For a NAS-oriented recorder, preserving keyframe-based boundaries is the sensible choice.

### Gap reporting

FFmpeg progress is insufficient to recreate decision 26's exact HLS coverage accounting. It can repair timestamps, skip unreadable segments or resume at a new live edge.

Go must distinguish:

- Known holes in the source timeline.
- Time spent disconnected that was subsequently recovered.
- Missing media before recording started.
- Media lost during process failure.

If the product requires today's precise verdicts, the media worker needs to report consumed source intervals and discontinuities. Wall-clock time between process restarts alone will produce incorrect partial-recording results.

---

## 5.4 FFmpeg input queues

**Recommendation — remove when direct ingestion is available.**

`internal/ffmpeg/ffmpeg.go` contains a custom queue implementation, multiple pipes, backpressure handling and lifecycle management.

Decision 27 explains why. With separate audio and video pipes, synchronous writes may deadlock when FFmpeg waits for the other input.

The implementation allows up to 64 MiB per input queue, plus an oversized individual segment. A recording with two inputs can consequently queue approximately 128 MiB before accounting for source downloads, probing, FFmpeg itself and other buffers.

Direct ingestion eliminates the reason for this machinery.

Retain:

- Process group management.
- Bounded stderr capture with stronger redaction.
- Exit monitoring.
- Graceful shutdown and kill deadlines.
- Deterministic clock interfaces.

Remove:

- `queue`.
- `Process.Write`.
- Input pipe selection.
- Per-pipe backpressure.
- The sample replay loop in `recorder/run.go`.

This should be particularly valuable on smaller Synology systems.

**Estimated removal: 150–220 lines in the FFmpeg wrapper, plus related recorder code.**

---

# 6. Capture output and live playback

## 6.1 Writing fMP4 segments

**Recommendation — keep the existing FFmpeg muxer.**

Fibre Recorder already delegates this correctly.

`internal/ffmpeg/tracks.go` builds essentially this output:

```bash
-f hls \
-hls_time 6 \
-hls_list_size 0 \
-hls_segment_type fmp4 \
-hls_segment_options use_editlist=0 \
-hls_flags independent_segments+temp_file \
-hls_fmp4_init_filename init.mp4 \
-hls_segment_filename 'seg-%05d.m4s' \
ffmpeg.m3u8
```

This is appropriate for:

- Watching while recording.
- Recovering completed segments after crashes.
- Stream-copy efficiency.
- Keeping unfinished media playable.
- Reasonable seeking granularity.

I would continue to use separate capture segments.

A single growing ordinary MP4 would complicate crash recovery and live playback. A plain `segment` muxer is also less useful here because the product already requires HLS.

FFmpeg's [HLS muxer](https://ffmpeg.org/ffmpeg-formats.html) provides the required features.

---

## 6.2 Live EVENT playlist generation

**Recommendation — delegate playlist composition while retaining storage commits in Go.**

The current implementation has several overlapping playlist responsibilities.

- FFmpeg writes `ffmpeg.m3u8`.
- `ffmpeg.Process.Segments` reads and parses it.
- Go updates `run.json`.
- `recorder.livePlaylist` generates another HLS playlist covering all runs.
- `ffmpeg/file.go` generates temporary HLS playlists for finalization.
- `finalize/index.go` generates the final VOD playlist.

For one uninterrupted run, FFmpeg can generate a usable EVENT playlist directly:

```bash
-hls_playlist_type event \
-hls_list_size 0 \
-hls_flags independent_segments+temp_file+program_date_time
```

FFmpeg also supports `append_list` and `discont_start`.

Those options do not fully replace the recorder's handling of multiple overlapping runs, fresh initialization sections, durable segment commits and start-from-the-beginning behaviour.

In particular:

- FFmpeg-generated programme-date-time is not necessarily the original provider's programme-date-time.
- The current `EXT-X-START:TIME-OFFSET=0` is important for AVPlayer.
- A restarted process may need a genuinely different initialization section.
- A playlist must never advertise a segment before the recorder has committed it.

### Target

Let the media worker produce the EVENT playlist and handle discontinuities.

Go owns the authoritative recording journal, file durability and publication order. It may atomically publish a playlist produced by the worker.

For cases that require composition across multiple processes, use an existing playlist library in the worker.

This also avoids repeatedly parsing a full growing media playlist and generating another complete playlist every time a segment appears.

Keep decisions 12, 22, 27 and 30's user-visible guarantees.

---

# 7. Finalization, MP4 parsing and HLS indexing

## 7.1 Joining runs

**Recommendation — keep FFmpeg stream-copy joining and simplify its preparation.**

The existing join implementation in `internal/ffmpeg/file.go` is fundamentally good.

It uses the concat demuxer with one local HLS playlist per run:

```bash
ffmpeg -nostdin \
  -protocol_whitelist file \
  -f concat -safe 0 -i runs.txt \
  -map 0 -c copy \
  -min_frag_duration 900000 \
  -movflags +empty_moov+default_base_moof+delay_moov+frag_keyframe \
  -use_editlist 0 \
  -f mp4 recording.mp4
```

Audio-only recordings instead use:

```bash
-frag_duration 2000000
```

I would preserve these choices initially.

Decision 28 records several important discoveries:

- The concat protocol can open too many segment files at once.
- Materializing another full intermediate MP4 increases storage requirements.
- AC-3 and E-AC-3 require delayed header generation.
- Explicit run durations prevent audio from overlapping the next run.
- Edit lists cause AVPlayer synchronization problems.

These are convincing reasons.

The simplification is to consume the worker's existing completed run playlists and structured durations, eliminating the need to reconstruct media information in Go.

The concat input file itself is process configuration. Generating a small `ffconcat` file from trusted local paths and worker-reported durations remains reasonable orchestration.

---

## 7.2 MP4 validation and duration calculation

**Recommendation — replace `internal/mp4` with FFprobe and, where required, an existing MP4 inspection tool.**

### Current implementation

| File | Lines |
|---|---:|
| `internal/mp4/boxes.go` | 211 |
| `internal/mp4/file.go` | 222 |
| `internal/finalize/finalize.go` | Approximately 120 lines of related measurement and verification |

The custom reader understands MP4 boxes, track timescales, sample durations, default sample values, fragment offsets and per-fragment timing.

This is unambiguously container work.

### FFprobe replacement

For metadata and basic validation:

```bash
ffprobe -v error \
  -show_format -show_streams \
  -show_data_hash sha256 \
  -of json \
  recording.mp4
```

For packet counts:

```bash
ffprobe -v error \
  -count_packets \
  -show_entries \
  stream=index,codec_type,codec_name,start_time,duration,nb_read_packets \
  -of json \
  recording.mp4
```

For detailed timing when stream-level duration is insufficient:

```bash
ffprobe -v error \
  -show_packets \
  -show_entries packet=stream_index,pts_time,dts_time,duration_time \
  -of compact \
  recording.mp4
```

The media worker can determine the maximum track end and return a small summary.

See the [FFprobe documentation](https://ffmpeg.org/ffprobe-all.html).

### What must be preserved

Decision 28 correctly identified that FFmpeg sometimes skips unreadable input and still returns success.

Consequently, finalization must continue checking:

1. Expected tracks.
2. Expected media counts where comparable.
3. Duration against the sum of input runs.
4. Missing or truncated source segments.
5. Output readability.

`-xerror` is useful, but it does not replace these validations.

Packet counting is also not universally equivalent to MP4 sample counting. Validate equivalence for the supported copy paths before retiring the current test expectations.

There is a further subtlety. If both FFprobe and FFmpeg read the same defective HLS playlist and skip the same segment, comparing their totals can pass incorrectly.

The better design records expected per-track counts during capture, where the media worker knows what it successfully muxed. It compares those against the finished output.

### NAS cost

The existing Go MP4 reader reads mostly headers. A full FFprobe packet scan reads substantially more data.

I would avoid:

- Starting FFprobe for each six-second segment.
- Decoding every frame during normal finalization.
- Collecting the full `-show_packets` output into memory.
- Performing several unnecessary full-file passes.

Use one probe per completed run or part, and obtain counters at capture time wherever possible.

For cases where fragment-level structural inspection remains necessary, [Bento4's `mp4dump`](https://www.bento4.com/documentation/mp4dump/) provides structured output:

```bash
mp4dump --format json --verbosity 1 recording.mp4
```

The goal should be structured results from existing media software. Go should have no replacement MP4 box parser.

---

## 7.3 The final byte-range HLS index

**Recommendation — eliminate the custom Go index writer, preserving the existing playback contract through an independently verified packaging solution.**

This is the most important exception to the seemingly obvious FFmpeg replacement.

### What happens today

`internal/finalize/index.go` is only 51 lines. It depends on the considerably larger internal MP4 reader.

It groups fragments into approximately six-second ranges, calculates initialization ranges and produces a VOD playlist over one or several MP4 files.

### Obvious FFmpeg replacement

FFmpeg can generate a single-file fragmented HLS output:

```bash
ffmpeg -f concat -safe 0 -i runs.txt \
  -map 0 -c copy \
  -f hls \
  -hls_time 6 \
  -hls_playlist_type vod \
  -hls_segment_type fmp4 \
  -hls_segment_options use_editlist=0 \
  -hls_flags single_file+independent_segments \
  -hls_segment_filename recording.mp4 \
  index.m3u8
```

This would eliminate substantial custom code.

**The repository already tested it. It failed an important acceptance criterion.**

### The M0 findings

[`docs/research/2026-12-13-m0-spike.md`](docs/research/2026-12-13-m0-spike.md) contains unusually useful device evidence.

| Output | AVPlayer | VLC seeking |
|---|---|---|
| FFmpeg single-file HLS | Worked | Failed |
| Fragmented MP4 with `empty_moov` and `mfra` | Worked | Worked |
| Tested `global_sidx` configuration | Failed | — |

The owner wants NAS users to have a normal, independently playable and seekable video file.

FFmpeg's HLS muxer explicitly sets the MP4 `skip_trailer` flag for its fragmented output. This explains the missing `mfra` index. See the [HLS muxer source](https://github.com/FFmpeg/FFmpeg/blob/master/libavformat/hlsenc.c).

The M0 reasoning still holds.

### Why `+faststart` does not solve this

For an ordinary MP4:

```bash
ffmpeg -i input.mp4 -map 0 -c copy \
  -movflags +faststart recording.mp4
```

This moves the MP4 metadata to the beginning through a second pass.

It does not produce the fragmented layout required for the existing byte-range HLS design. FFmpeg also documents that `faststart` is unsuitable for fragmented output. See the [MOV/MP4 muxer documentation](https://ffmpeg.org/ffmpeg-formats.html).

### Replacement options, in order

**Option A — investigate an FFmpeg-based packaging worker.**

Keep the MOV muxer that produces the known-good MP4 format. Use FFmpeg's library interface to control fragment flushing and report output offsets during muxing.

FFmpeg provides `frag_custom`, explicit fragment flushing and output positions through its [muxing API](https://ffmpeg.org/doxygen/trunk/group__lavf__encoding.html) and [AVIO interface](https://ffmpeg.org/doxygen/trunk/avio_8h.html).

This potentially avoids reopening the output and reconstructing its layout.

The worker would still need an HLS playlist generator. Use an existing library for it.

**Option B — evaluate Bento4 packaging.**

Bento4's `mp4dash` supports HLS generation and unsplit media. An initial investigation could use:

```bash
mp4dash --hls --no-split --use-segment-list recording.mp4
```

Its [implementation](https://github.com/axiomatic-systems/Bento4/blob/master/Source/Python/utils/mp4-dash.py) contains byte-range playlist generation.

The important acceptance question is whether it can reference the existing multiplexed MP4 layout without changing the files, splitting audio and video or requiring an incompatible rendition structure. I have not established that compatibility.

**Option C — change the final storage contract.**

If the owner accepts a different file layout, alternatives become much simpler:

- Retain finalized HLS segments permanently.
- Produce a conventional `+faststart` MP4 for download and a separate HLS asset for playback.
- Serve a normal MP4 directly for finished single-part recordings, with HLS for live and multipart playback.

These options change storage requirements or client behaviour. They need a product decision.

**My preference is to preserve the current single-file contract and investigate A and B.** The existing evidence is too strong to assume `single_file` is an acceptable drop-in replacement.

---

## 7.4 Crash safety and storage transactions

**Recommendation — keep these in Go.**

The finalizer's storage handling is not excessive media processing.

Preserve:

- `run.json` or an equivalent durable capture journal.
- Verification that segment files exist and have the expected sizes.
- Recovery after an incomplete recording.
- Disk reserve checks.
- Serialized finalization.
- Temporary output under `.finalize/`.
- Durable moves and atomic publication.
- `recording.json`.
- Publishing `index.m3u8` last as the commit point.
- `mp4_pending` and retry behaviour.
- Retention of original runs while an existing playback session needs them.

An FFmpeg exit code does not establish that the recorder has committed a complete recording.

Decisions 22, 28 and 30 remain sound.

One possible future optimization is to avoid the final remux entirely for an uninterrupted recording, provided a media tool can produce the final seekable file during capture and support equivalent crash recovery. I would investigate this after removing the custom parsers.

It could save more NAS disk I/O than any individual Go refactoring.

---

## 7.5 Thumbnails

**Recommendation — keep the current implementation.**

Thumbnail extraction already follows the owner's principle.

`internal/ffmpeg/file.go` uses:

```bash
-use_mfra_for pts \
-noaccurate_seek \
-ss "$POSITION" \
-i recording.mp4 \
-map 0:v:0 -frames:v 1 \
-vf "yadif=deint=interlaced,scale=640:'2*trunc(320/dar)',setsar=1" \
-q:v 4 -f image2 -update 1 thumbnail.jpg
```

Go chooses a position approximately 10% into the recording, chooses the correct part and publishes the resulting image.

FFmpeg handles seeking, decoding, deinterlacing, aspect ratio and JPEG encoding.

That is exactly the desired division of responsibility.

---

# 8. Playback

**Recommendation — keep `internal/playback` and the HTTP serving implementation.**

There is little excess media work here.

`internal/playback/playback.go` manages:

- Random playback grants.
- Token hashes.
- Expiration and revocation.
- Recording ownership.
- Safe file opening.
- Existing sessions that still rely on capture segments.
- Closing active transfers when access is revoked.

`internal/api/playback.go` serves files through `http.ServeContent`, including HTTP range requests.

No video is transcoded during playback.

This is desirable on a NAS. The cost of another viewer should primarily be file reads and network traffic.

The M0 research also showed that AVPlayer's range requests work with standard Go HTTP serving.

Do not introduce a continuously running FFmpeg process per viewer.

The only media-specific logic to move out is the residual playlist inspection in `recorder.LiveState` and the generation of playlists elsewhere.

---

# 9. Other unnecessary complexity

Outside the media pipeline, I found comparatively few areas where substantial removal seems justified.

## M3U and XMLTV — keep

`internal/m3u` has 275 lines and `internal/xmltv` has 391.

These parse the channel catalogue and programme guide, with provider-specific metadata and stable channel identities. FFmpeg does not offer a replacement for the recorder's catalogue and scheduling requirements.

The distinction between an IPTV channel M3U and an HLS media playlist is important. The former belongs in Go.

## Scheduler persistence — simplify cautiously

`internal/scheduler/recording.go` manually keeps the SQL column list, serialized values and scanning order synchronized.

That introduces avoidable maintenance risk. A generated query or persistence layer could reduce duplication.

The explicit state machine itself is valuable. I would retain the work from decision 33 and avoid combining the recording lifecycle with the underlying FFmpeg process lifecycle.

## Discovery — reconsider the custom implementation periodically

`internal/discovery` contains approximately 663 lines implementing a dedicated mDNS responder, message parsing, sockets and interface tracking.

Decision 31 documents concrete reasons for avoiding existing libraries, including container interface churn and macOS network changes.

This is a plausible future simplification if an existing library passes the current test cases. It is well below the media pipeline in priority.

## Configuration — modest simplification

`internal/config/keys.go` uses reflection to enumerate configuration fields and apply environment variables and command-line overrides.

It works, but generated configuration bindings could simplify this if the configuration grows considerably. There is little immediate benefit in adding a dependency just for the current number of settings.

## Library refresh — preserve the important parts

`internal/library/refresh.go` is 640 lines. Extracting channel matching, guide import and refresh scheduling into separate files would improve readability.

The actual matching passes, generation checks, streaming XML processing and atomic guide replacement solve legitimate consistency problems. Removing them would have little relationship to the media principle.

---

# 10. Reasons from the existing specifications and decisions

The important documents are the [design specification](docs/specs/2026-12-13-fibre-recorder-design.md), [decision log](docs/decisions.md), M0 research and the F3–F9 implementation plans.

I would revise the architecture documented there as follows.

| Decision | Original rationale | Assessment under the new principle |
|---|---|---|
| 3, 24 | Restrict outbound destinations and protect credentials | **Still valid.** Preserve enforcement. |
| 4 | One independently useful MP4 plus HLS byte ranges | **Still valid.** Device evidence supports it. |
| 5 | Copy video and convert incompatible audio | **Still valid.** FFmpeg already does this. |
| 11 | Go fetches and handles media, FFmpeg only remuxes | **Supersede.** This is the central architectural reversal. |
| 12 | Watch during recording | **Still valid.** FFmpeg's HLS muxer is appropriate. |
| 13 | Respect provider connection limits | **Still valid.** Avoid independent remote probing and uncontrolled variant fetching. |
| 14 | Skip unsupported subtitles | **Still valid.** Express through track policy and mapping. |
| 22 | Isolate format changes and recover safely | **Still valid.** Move format handling to the media worker. |
| 26 | Implement a custom Go HLS client | **Supersede implementation.** Preserve required provider behaviour as acceptance tests. |
| 27 | Go observes keyframes and codec changes | **Supersede implementation.** Retain recording semantics. |
| 28 | Validate joins, preserve synchronization and VLC seeking | **Still valid.** Replace the container inspection mechanism. |
| 30 | Stable playback sessions across finalization | **Still valid.** Keep in Go. |
| 38 | Repackage packed AAC into MPEG-TS in Go | **Supersede.** Use FFmpeg's HLS timestamp handling. |

The most useful outcome of the earlier work is its collection of concrete failure cases. Those should remain even after deleting the implementation that originally solved them.

---

# 11. Migration sequence

I would avoid replacing the entire capture system in one change.

### Phase 1 — Establish the new media boundary

Define a process interface for capture, monitoring and finalization.

An illustrative interface:

```go
type MediaWorker interface {
    Start(context.Context, CaptureRequest) (CaptureProcess, error)
    Probe(context.Context, string) (MediaInfo, error)
    Finalize(context.Context, FinalizeRequest) (MediaInfo, error)
    Thumbnail(context.Context, ThumbnailRequest) error
}
```

The worker should report information such as:

```text
SourceOpened
TracksSelected
RunStarted
SegmentCommitted
SourceGap
FormatChanged
Progress
RunClosed
```

No `[]byte` media chunks, packet types, MP4 structures or codec headers should appear in the Go recording interface.

Keep the existing backend temporarily for comparison.

### Phase 2 — Prove direct FFmpeg capture

Build a second capture backend using the existing output format.

Test the simplest sources first:

1. Continuous HTTP MPEG-TS with H.264 and AAC.
2. MPEG-TS with MP2 conversion.
3. Muxed HLS.
4. HLS with separate TS and fMP4 audio.
5. HLS with packed AAC.

Resolve the source network policy and credential-handling design before enabling this backend for arbitrary user-provided playlists.

### Phase 3 — Resolve the difficult media cases

Prototype the capabilities that determine whether the CLI is sufficient.

- Midstream resolution and audio changes.
- Single-connection probing.
- HLS programme-date-time alignment.
- Variant pinning and provider connection limits.
- Exact segment resume.
- Source gap reporting.

This determines the minimum additional worker functionality needed.

### Phase 4 — Remove the Go input pipeline

Delete the custom media processing once the replacement meets the agreed requirements.

The intended end state removes:

```text
internal/mpegts/
internal/mediatime/
internal/hls/
internal/source/
```

Any remaining source resolver should contain only authenticated URL resolution, policy and process configuration.

Remove the two-input queue system and substantially reduce `recorder/capture.go` and `recorder/run.go`.

### Phase 5 — Replace MP4 inspection and packaging

Independently migrate validation to structured probe results.

Then prove the final packaging option against the existing M0 device matrix. Only after that should the old MP4 reader and index writer disappear.

Continue supporting existing recordings throughout the migration. There should be no requirement to regenerate an owner's library.

---

# 12. Acceptance tests and NAS performance

The repository has a strong collection of synthetic fixtures. I would reuse them as black-box tests for the replacement worker.

The most important acceptance criteria are:

| Test | Required behaviour |
|---|---|
| HTTP connection drops | Controlled retry and accurate interruption events |
| Signed URL expires | Fresh URL resolved without leaking credentials |
| One-stream subscription | No unintended duplicate provider connection |
| HLS sequence numbers restart | No uncontrolled duplication or omission |
| Different audio and video sequence numbers | Correct synchronization |
| Packed AAC with ID3 timestamps | Correct offsets, including short segments and gaps |
| MPEG timestamp rollover | No 26.5-hour displacement |
| Added Dolby audio or resolution change | New valid run and compatible final parts |
| Missing or corrupted segment | Finalizer detects loss even if FFmpeg exits successfully |
| Process killed mid-segment | Previously committed media remains playable |
| Disk full | Existing media retained and finalization retried |
| Playback during finalization | Existing session continues uninterrupted |
| Apple devices and VLC | Seeking and format transitions match M0 |
| Multi-hour recording | Stable memory, file handles and disk throughput |

Retain fake-clock Go tests for scheduling, retries and recovery. Media behaviour should be tested using real subprocesses and controlled synthetic sources.

The Linux guide currently promises FFmpeg 6.1 or later. Docker installs Debian's FFmpeg, while macOS uses Homebrew. The installed version I checked is 9.1. Options and demuxer behaviour differ across these builds. For example, newer bounded HTTP reconnect options are absent from the [FFmpeg 6.1 HTTP implementation](https://github.com/FFmpeg/FFmpeg/blob/n6.1/libavformat/http.c).

I would explicitly test the minimum supported version, the Docker image and the macOS version.

For NAS benchmarking, measure two simultaneous recordings plus one finalization. Compare resident memory, CPU time, network connection counts, disk reads and writes, and time to the first playable segment.

The largest likely memory saving is removing Go's segment buffers and per-input queues. The main potential regression is replacing cheap MP4 header inspection with full-file FFprobe scans.

I did not run the repository's full Go test suite, device playback tests or NAS benchmarks during this read-only review. The in-memory experiments establish specific FFmpeg behaviours, and the wider compatibility recommendations still need those acceptance tests.

---

# 13. Ranked recommendations

Estimates below are **gross existing production Go lines removed**, excluding tests and any new worker or orchestration code. The ranges are approximate and avoid counting the same shared code twice.

Effort is S for a localized change, M for several coordinated changes, and L for a new backend or substantial compatibility work.

| Rank | Recommendation | Lines removed | Effort | Risk |
|---:|---|---:|:---:|:---:|
| 1 | Introduce the media-worker boundary, secure source access and structured process reporting | 0–50 | M | Medium |
| 2 | Replace packed AAC parsing and MPEG-TS generation with FFmpeg's HLS demuxer | 316 | M | Medium |
| 3 | Replace HTTP TS reading, sampling and dual-pipe buffering with FFmpeg ingestion | 350–500 | M | Medium–high |
| 4 | Replace the custom HLS client, playlist parser and audio alignment | 1,150–1,350 | L | High |
| 5 | Replace the MPEG-TS splitter and codec-change detection with media-worker functionality | 600–750 | L | High |
| 6 | Simplify capture orchestration, track handling, timestamp and gap processing | 350–500 | M | Medium–high |
| 7 | Replace MP4 parsing, sample validation and duration measurement | 430–520 | M | Medium |
| 8 | Delegate final byte-range indexing and multi-run live playlist composition | 110–180 | L | High |
| 9 | Simplify scheduler persistence and reconsider the custom discovery implementation | 50–400 | M | Medium |
| 10 | Keep FFmpeg remuxing, thumbnails, crash-safe storage, authenticated playback, scheduling and M3U/XMLTV | 0 | S | Low |

**My final recommendation is to adopt FFmpeg-first capture and packaging, with no handwritten media parsers in the Go executable.** Preserve the recorder's security, reliability and playback requirements as acceptance criteria. The architecture should make every remaining piece of custom media work exceptional, isolated and justified by a demonstrated limitation of the available media tools.