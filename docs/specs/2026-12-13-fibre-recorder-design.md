# Fibre Recorder: design

Status: draft for review, 13 December 2026. Sources: [`../handover.md`](../handover.md) (the original brief) and [`../decisions.md`](../decisions.md) (decisions 0–18, which win where they differ from the brief). This spec is the self-contained reference for planning and implementation.

## 1. Goal

Fibre Recorder is a headless, self-hosted IPTV recorder. It imports M3U playlists and XMLTV guides, records programmes from MPEG-TS and HLS streams, and serves the recordings as HLS to Fibre Tuner (iOS, iPadOS, macOS, tvOS) and to any other client. It runs in Docker (Synology and other NAS, Linux, Raspberry Pi) and natively on a Mac. No cloud account, no external database, no other services.

It must work out of the box: sensible defaults, one config file that lists every option, pairing without typing tokens. It will be open-sourced, so nothing private goes into the repository (decision 0).

**Not in scope:** DRM circumvention, redistributing streams, a web UI (M1), recording sources other than playlists the user adds.

## 2. Glossary

- **Playlist:** an M3U file the user adds (URL, optional XMLTV guide URL). Both URLs are secrets.
- **Channel:** an entry in a playlist, with a stable id across refreshes.
- **Programme:** a guide entry (XMLTV `programme`) for a channel.
- **Recording:** one scheduled capture of a channel over a time window, and its result.
- **Run:** one continuous connection-and-ffmpeg process within a recording. Reconnects start new runs.
- **Part:** one MP4 file of a finished recording. Usually one; a format change between runs makes more.
- **Person:** whoever pairs a client, or the admin. Recordings and playlists belong to people (decision 34).
- **Session:** a scoped, expiring playback grant whose token is part of the media URL path.

## 3. Architecture

```text
Fibre Tuner · third-party clients · curl
        │  REST /api/v1 (device token) · signed HLS paths · Bonjour
        ▼
  api ── auth (admin token, device tokens, pairing codes)
   │
   ├─ library ── playlists (M3U) → channels       ┐
   │             guide (XMLTV) → programmes       ├─ every fetch via egress
   ├─ scheduler ── timers, conflicts, guide-follow │
   ├─ recorder ── one job per recording            │
   │     source (TS reader | HLS client) ──────────┘
   │       └─ pipe ─► ffmpeg (no network) ─► fMP4 segments + EVENT playlist
   │     finalizer ─► join to .mp4, byte-range index, ffprobe, thumbnail
   ├─ media ── serves index / MP4 ranges / live segments behind sessions
   └─ store ── SQLite (WAL, migrations), daily snapshots
```

One Go process. Packages under `internal/`:

| Package | Responsibility |
|---|---|
| `config` | Defaults < TOML file < `FIBRE_RECORDER_*` env < flags (§9). Writes the commented default file on first start. |
| `egress` | The only outbound HTTP client. Its dialer checks each resolved address at connect time against the source policy (§8.2), so redirects, nested manifests and DNS rebinding are covered. Caps response sizes, sets timeouts. |
| `m3u`, `xmltv` | Lenient, size-limited parsers (fuzzed). |
| `library` | Stores playlists, channels and programmes; refreshes them (playlist daily, guide every 6 h by default); resolves a channel to its current stream URL. |
| `source` | `ts`: HTTP byte stream. `hls`: our HLS client (pin one variant, follow the media sequence, fetch segments in order, line up a separate audio rendition). Both hand over chunks with run boundaries and known gaps, and go on after an error when asked again (decision 26). Uses `hls` (playlist parser) and `mediatime` (first timestamp of a segment). |
| `mpegts` | Packets and programme tables; finds where the format of a transport stream changes and cuts it there. |
| `ffmpeg` | Process supervisor: argument arrays, own process group, bounded stderr capture, EOF-then-SIGTERM-then-SIGKILL stop, probing, track map. `-protocol_whitelist pipe,file`, or `http,tcp` for HLS through the egress proxy. |
| `recorder` | One job per recording: runs and their manifests, live playlist, reconnect backoff, end, disk reserve, gap accounting, verdict. Knows no database: events and the result go to its caller (decision 27). |
| `finalize` | Join runs into MP4 parts, validate, write the byte-range index, thumbnail. Idempotent. |
| `scheduler` | Timers, concurrency and per-playlist limits, conflicts, guide-follow, restart reconciliation. |
| `api`, `auth`, `media`, `discovery`, `store`, `clock` | HTTP handlers from the OpenAPI contract; tokens, pairing, rate limits; media serving; Bonjour; SQLite; time source. |

Test seams: `clock.Clock`, the `egress` resolver/dialer, `source.Source`, the ffmpeg runner, the free-space provider. No other speculative interfaces.

## 4. Data

SQLite in WAL mode with a busy timeout and versioned migrations. Times are stored in UTC and exposed as RFC 3339. Ids are opaque (UUIDv7).

Migrations 007 and 008 were rc.13's, which kept recordings, people and devices in an event log (decisions 44 to 48, taken back by decision 49). Their numbers stay unused. A database that rc.13 made is set aside at start into `rc13-<time>`, with rc.13's event log, socket and backups; the recorder then starts fresh, and the admin token stays. If only rc.13's event log is there, next to a database of this line, only the event log and the socket go. A set-aside that a crash interrupted goes on into the same folder at the next start (the file `rc13-moving` names it).

| Table | Fields | Rules |
|---|---|---|
| `people` | id, name, created | `admin` is there from the start. A person stays when their devices are revoked. |
| `playlists` | id, url†, guide_url†, the playlist's own `url-tvg`†, connection_limit, refresh state for playlist and guide (last success, next due, last error, failures in a row, generation), timestamps | † never returned in full (API shows `https://host/•••`), never logged. One row per address, whoever adds it (decision 34f). |
| `playlist_people` | playlist_id, person_id, name, `client_ref`, and the url†, guide_url† and connection_limit this person last sent | Who has which playlist, and what they call it. A known `client_ref` of the same person replaces instead of adding (decision 25); what hasn't changed since doesn't change the playlist (decision 34g). Without people, a playlist is deleted. |
| `channels` | id, playlist_id, position, name, number, group, logo, tvg_id, tvg_name, stream_url†, user agent and referrer from the playlist, gone_at | Stable id on refresh: match by `tvg-id`, then name, then URL (five passes, decision 25c). Missing from a refresh → `gone_at` set, row kept; back again → same id. |
| `programmes` | channel_id, start, end, title, subtitle, description, episode, category, image | Past programmes kept 1 day; 14 days ahead at most. No XMLTV id: identity is (channel, start, title). A guide import stages in `guide_staging`, then swaps in one short transaction (decision 25f). |
| `recordings` | id, origin (`programme`, `manual`, `now`), title, channel_id, channel_name (snapshot), programme snapshot (title, subtitle, description, episode, category, image, original start/end, and a short form of what the channel had around it), follow_guide, where the guide last had it, start/end, padding before/after, when its times were asked for, effective start/end, whether it had to wait for a slot, `state` (§5), outcome and reasons, why its files wait, apple_playable, tracks, parts, duration, bytes, relative dir, timestamps | The programme snapshot never changes after creation; only times move (§6.5). The status isn't stored: it follows from state and outcome. A deleted playlist leaves finished recordings with no channel_id. |
| `recording_people` | recording_id, person_id, by_hand | Whose recording it is: usually one person's, more if several booked the same programme (decision 34d). `by_hand` is 0 if this person wants it only because of a series. |
| `series` | id, title, show, family, channel_id, at_minute, days, zone, evening_minute, repeats, paddings, timestamps | A rule that books episodes (§6.7, decision 58). |
| `series_people` | series_id, person_id | Whose rule it is. |
| `series_episodes` | series_id, recording_id, programme, guide_start, title, episode, version, state | What became of a showing: `planned`, `had`, `missing` or `skipped`. Stays when the recording is deleted. |
| `series_showings` | series_id, start, end, title, episode, version | What the guide had of the show in the last 30 days: it tells an episode's text from the show's. |
| `recording_positions` | recording_id, person_id, position | How far each person has watched it, the same on all of their devices (decision 55). No row: from the start. Goes with the recording, and when somebody leaves theirs to others. |
| `recording_events` | recording_id, at, kind, detail | Kinds: `scheduled`, `changed`, `moved_by_guide`, `guide_ambiguous`, `conflict`, `late_start`, `started`, `gap`, `reconnected`, `part_started`, `audio_converted`, `track_skipped`, `stopped`, `cancelled`, `mp4_pending`, `finished`, `failed`. What a stream can repeat all night stops at 500 per recording. |
| `devices` | id, person_id, name, token_hash, created, last_seen, revoked_at | Revoked rows are kept. |
| `pairing_codes` | id, person_id (who made it), code_hash, created, expires, used_at, failures | In the database so `fibre-recorder pair` works next to the running server (decision 23). |
| `idempotency_keys` | person_id, key, fingerprint (SHA-256 of the booking as it was understood), recording_id, created | Kept 24 h. |

## 5. Recording states

One column, `state`, says where a recording is. Clients see the coarser `status`, which follows from it (decision 33).

| State | Meaning | Status |
|---|---|---|
| `scheduled` | booked | `scheduled` |
| `waiting` | it's time, but others are in the way | `scheduled`, phase `waiting` |
| `recording` | its time is on; the capture says how it goes: phase `connecting`, `capturing` or `interrupted` | `recording` |
| `ending` | its time is over, or it was stopped; capture writes what it still has | `finalizing` |
| `joining` | its files are being made | `finalizing` |
| `pending` | it has its outcome, but the files can't be made yet | the outcome |
| `tidying` | it has its files; the thumbnail, or somebody who still watches the segments, is missing | the outcome |
| `done` | nothing is left to do | the outcome |
| `deleting` | its files are being deleted, then it's gone | `deleting` |

The outcome is `completed`, `partial`, `failed` or `cancelled`.

```text
scheduled ◄──► waiting
    └──────┬──────┘
         start
           ▼
       recording ──end, stop──► ending ──capture──► joining ──join──► tidying ──tidy──► done
                                                       │                 ▲
                                                     defer             join
                                                       └──► pending ─────┘
fail, cancel ──► done                                   delete ──► deleting ──► gone
```

These are all the steps there are. The same table is in the code (`internal/scheduler/state.go`), and a test compares the two.

One function, `take`, is the only way a recording's state, outcome and finish change. In one transaction it checks the step, moves the state, sets the outcome, writes the step's event (and `finished` when a recording starts to show its outcome on its own), and saves the row with its `status`: what clients see (§9.4). A test fails if other code sets the state, the outcome or the finish. The code's table also says which event each step writes and which outcome it gives (`fail` → `failed`, `cancel` → `cancelled`).

| Step | From | To | When |
|---|---|---|---|
| `block` | `scheduled` | `waiting` | It's time to start, but there's no room. |
| `unblock` | `waiting` | `scheduled` | The guide or the user has moved it to later. |
| `start` | `scheduled`, `waiting` | `recording` | It's time, and there's room. |
| `end` | `recording` | `ending` | Its time is over. |
| `stop` | `recording` | `ending` | The user has stopped it. |
| `capture` | `recording`, `ending`, `joining` | `joining` | Capture is over, and there are media. After a restart this happens again. |
| `defer` | `joining`, `pending` | `pending` | The files can't be made for now. |
| `join` | `joining`, `pending` | `tidying` | The files are there. |
| `tidy` | `tidying` | `done` | Thumbnail, segments: all done. |
| `fail` | `scheduled`, `waiting`, `recording`, `ending`, `joining`, `pending` | `done` | There's nothing to play: its time passed, nothing came, or it's lost. |
| `cancel` | `scheduled`, `waiting`, `ending` | `done` | Called off, or stopped before there were media. |
| `delete` | `scheduled`, `waiting`, `ending`, `joining`, `pending`, `tidying`, `done` | `deleting` | The user has deleted it. |
| `withdraw` | `scheduled`, `waiting` | `deleting` | Only series wanted it, and they don't any more (§6.7). |

- Transitions are atomic: they read and write in one transaction that holds the write lock from its start. What a user would want to know becomes an event.
- The database is the only truth. One loop compares it with what is going on, whenever a booking changes something, when something is due and at least every 30 s, so a restart, a changed guide and a jump of the clock all take the same path.
- **`recording` means that its time is on.** Whoever reads a recording whose time is over gets it as `ending`, also if nobody has written that yet. Lists filtered by status and the playlist check (§6) read the stored `status` the same way: `recording` whose end has passed is `finalizing`; tests hold the SQL and the Go rule together. So stopping it after its end changes nothing, and a later end is refused. If a later end comes at the last moment, the capture goes on; if it has passed, too, by then, the rest is missing.
- **Cancel** without media → `cancelled`. Cancelling again changes nothing. Cancel with media → stop, finalize → `partial`, reason `stopped_by_user`. Material is never discarded implicitly.
- **`completed`:** the whole effective window was captured, gaps within the tolerance (default 10 s total).
- **`partial`:** playable media, but the start was missed, gaps exceeded the tolerance, or it was stopped. Reasons: `late_start`, `gaps`, `stopped_by_user`, `disk_full`, `conflict`.
- **`failed`:** no playable media. Reasons: `missed`, `conflict` (no slot until its time had passed), `source_unavailable`, `unsupported_format`, `disk_full`, `internal`.
- What there is so far (tracks, duration, size, phase) is told as the capture has it now; it's stored every few seconds.
- `playback_available` is independent of status: true from the first segment on (watch while recording), until the recording is deleted.
- `DELETE` removes metadata and media. Refused (`409`) only while `recording`. Whatever works on the recording is stopped first. If its files can't be deleted, it stays `deleting`, can't be played any more, and it's tried again after 30 s, then less and less often, at least once an hour, and after a restart. An empty recordings folder means that its disk is away: then nothing counts as deleted. Playback sessions end at once.

## 6. Recording engine

### 6.1 Scheduling

- Create validates the channel, the window (end in the future, length ≤ `max_duration`, default 12 h) and padding (defaults 2 min before, 10 min after). The recording is committed before the response.
- `start_at` in the past with `end_at` in the future: start now, event `late_start`, and the result can at best be `partial`. Padding never begins before the times were asked for: a programme booked one minute before it starts has one minute of padding and can still be `completed`.
- **Record now** (decision 20): `now: true`. The effective start is the server's clock at the request; capture starts at once (no 30 s pre-roll, padding before is 0), so the window begins when the user asked and a full capture is `completed`, not `late_start`.
  - No range: the programme on air on that channel (guide entry with start ≤ now < end) becomes the snapshot; effective end = its end + `padding_after` (default from config, overridable in the request); `follow_guide = true`, so an overrunning programme extends the recording (§6.5). Title from the programme.
  - `duration_seconds` (≥ 60, ≤ `max_duration`) or `end_at`: an exact window, no padding, `follow_guide = false`. Title from the programme on air if there is one, else the channel name, unless the request gives `title`.
  - No programme on air and no range: effective end = now + `now_without_guide` (default 1 h), event `scheduled` with detail `no_guide`.
  - Conflicts and connection limits as below; a `409` means nothing started. The response carries the effective start and end, so clients can show "records until 21:55".
- **Admission window:** a recording occupies a capture slot and a playlist connection from its preflight (effective start minus 30 s, §6.2) until capture has stopped. Conflicts and connection limits are computed over that window, so back-to-back bookings on a one-connection playlist hand over cleanly: the earlier recording ends 30 s before the later one's start rather than both connecting at once.
- **Limits:** at most `max_concurrent` (default 2) recordings at once, and per playlist at most its connection limit (unset by default).
- **Padding gives way** (decision 29b): when a limit would be exceeded only through padding, the earlier recording ends 30 s before the later one's start, and the later one goes without its padding before. Both get the event `conflict` with the other's id and the new window. If the neighbour is cancelled, the padding comes back.
- **Conflicts:** a real overlap beyond a limit is a `409` (problem details) that lists the recordings in the way, and nothing is booked. The same goes for a booking that would take another one's place, and for `PATCH`. Nothing is dropped silently.
- Runtime overlaps (from guide moves, §6.5): the recording that started first keeps running; the other waits (event `conflict`) and starts when a slot frees or when only padding is left of another one (`partial`, reason `conflict`). If its time passes first, it's `failed` with `conflict`.
- One without a place goes without its padding before, so that padding never takes the place of a programme that is due.
- **The same programme** (decision 34d): if a scheduled or running recording already follows the programme on this channel, a booking that would follow it too joins that recording, with the longer padding of the two. Nothing new is made.
- A manual recording (`start_at`) is at least a minute long. At most 1000 recordings can be scheduled (`409 limit_reached`).

### 6.2 Start

At effective start minus 30 s: resolve the channel's stream URL from the stored playlist, again for every connection. If a connection delivered nothing, ask for a refresh of the playlist (limited in the library, decision 27d) and go on retrying. Open the source, then let ffmpeg probe it (bounded, 10 s). What arrives before the effective start is kept: cutting it off would cost a picture group.

**Track map** (deterministic): the first video stream (if several, the highest resolution); every audio stream. AAC, AC-3 and E-AC-3 are copied (copied AAC from TS needs `-bsf:a aac_adtstoasc`, M0); MP2 is converted to AAC (128 kbit/s per stereo pair, event `audio_converted`). Subtitles inside MPEG-TS and data streams are skipped (event `track_skipped`); WebVTT that comes with HLS is recorded (§6.3). Video is always copied; MPEG-2 or any video codec not in {H.264, HEVC} sets `apple_playable = false`. For HLS sources, one variant is pinned for the whole recording (the highest bandwidth with video ≤ 1080p; `sources.max_height` changes the limit, 0 removes it).

**Supported HLS input in M1:** unencrypted live media playlists with TS or fMP4 segments (including `EXT-X-BYTERANGE` and `EXT-X-MAP`), muxed, or with one separate audio rendition, which may also be packed AAC. ffmpeg reads them itself (decision 42, plan "ffmpeg first" step 4): Go loads the master and the chosen media playlists once, picks the variant and its audio rendition, and hands ffmpeg a master playlist with just those two; ffmpeg fetches the segments through the egress proxy (§8.2), lines up separate audio by its timestamps and reads packed AAC's ID3 timestamps. It starts three segments behind the live edge. Encrypted streams (`EXT-X-KEY` other than `NONE`) fail with `unsupported_format`, as do playlists with variables (`EXT-X-DEFINE`) and DASH; other packed audio is ffmpeg's to read or refuse.

### 6.3 Runs

- ffmpeg reads MPEG-TS from `pipe:0` and writes `runs/NNN/init.mp4` and `runs/NNN/seg-NNNNN.m4s`, about 6 s each, cut at keyframes. No edit lists (`use_editlist=0`): AVPlayer ignores them in HLS, and sound and picture would be apart by as much as one starts before the other.
- **Run boundaries without a reconnect:** a source discontinuity, an init change, or a format change (another codec, profile, size or decoder configuration of a recorded track, or a stream added to the programme) ends the current run and starts a new ffmpeg process on the same connection. ffmpeg finds the change and Go compares (decision 42h): a first ffmpeg process reads the source (MPEG-TS that Go pipes in, or an HLS stream it loads itself) and cuts it at every keyframe (every second without video, every half second for HLS), ffprobe reads each piece's format, and a piece in another format starts the next run. Where the first process leaves a hole between pieces (an HLS segment that couldn't be loaded; ffmpeg closes holes over 10 s), the run ends and the next starts after a known gap. Every run starts at a keyframe, so a change between two keyframes takes effect at the next one; the sound of that picture group may not decode. A track that is silent when the connection starts is left out; when it can be heard, a new run starts with it. A codec change on the same PID, or a stream the first process didn't know of, restarts that process (for HLS, with a new connection): what it still had is lost, and the gap before the next run counts as unknown. So a mid-broadcast switch (ads in another resolution, an added Dolby track) never ends up inside one init segment. Each run records its format fingerprint (§6.4) in its manifest.
- **Run manifest:** `runs/NNN/run.json` (format fingerprint, start by our clock, seconds missing before the run, segments with duration and size) is rewritten atomically after each segment, before the segment is listed in the playlist. It's the durable record of what a run contains; segments not listed in it don't exist for playback or finalize.
- Go publishes the served playlist `runs/live.m3u8` atomically (write temporary file, rename): an `EVENT` playlist over all runs with `EXT-X-DISCONTINUITY` and a fresh `EXT-X-MAP` at each run boundary. `EXT-X-START` makes players begin at its start instead of the live edge (decision 30).
- **Subtitles** (decision 56): Go loads the WebVTT tracks of the chosen HLS variant itself, next to the first ffmpeg process. Each cue is moved from the stream's clock (`X-TIMESTAMP-MAP`) to its run's time and appended to `runs/NNN/subtitles-<n>.vtt` once its pictures are in a run; `run.json` lists these files. Nothing waits for them, and what can't be had is the event `subtitles_missing`.
- **Errors:** source error, stall (no data for 15 s; for HLS, ffmpeg's `-rw_timeout` of 15 s, and no piece for 30 s), the end of an HLS playlist, or ffmpeg exit → new run after backoff (1 s, doubling, max 30 s) until the window ends. Gaps are measured on the wall clock, unless the first ffmpeg process's piece times show them, and recorded as events. No busy loops.
- **End:** at effective end Go closes the pipe (for HLS, it stops the first process); ffmpeg finishes on EOF. Runs start by our clock: when the media came, less how far behind the live edge an HLS stream starts. ffmpeg doesn't hand on `EXT-X-PROGRAM-DATE-TIME`, so the wall clock decides the end, also for HLS. `completed` is judged on media coverage (wall clock minus gaps), with the tolerance below. After 10 s: SIGTERM to the process group; after 5 s more: SIGKILL.
- **Verdict:** missing media is a late start, plus the gaps, plus what's missing at the end. Up to `gap_tolerance` (10 s) in total the recording is `completed`.
- **Disk:** free space under `/recordings` is checked before start and every 10 s. Below `disk_reserve` (default 2 GB) every capture stops cleanly and becomes `partial`/`failed` with `disk_full`. Nothing is deleted automatically.

### 6.4 Finalize

Idempotent; safe to re-run after a crash.

0. **Space:** before joining, free space must cover the runs' total size plus `disk_reserve` (the join writes a full copy before the runs can go). If it doesn't, the recording keeps its run segments as a finished HLS playlist (`EXT-X-ENDLIST`), is fully playable and gets its final status, event `mp4_pending` with the reason; finalize retries every 10 minutes and after each restart. The same fallback applies when a join or its validation fails; then the wait doubles each time, up to 24 h.
1. Group consecutive runs with the same format fingerprint: per track the codec, profile and level, decoder configuration (SPS/PPS or AudioSpecificConfig hash), resolution, sample rate and channel layout, time base, language, plus the track layout. Each group → one part: ffmpeg concat demuxer with one HLS playlist per run, `-c copy`, `-movflags +frag_keyframe+empty_moov+default_base_moof+delay_moov -use_editlist 0` (one fragment per keyframe, or every 2 s without video; `delay_moov` because AC-3 and E-AC-3 need it, and then the edit lists have to be turned off, see §6.3; ffmpeg appends an `mfra` index, which VLC uses to seek). Not `global_sidx`: AVPlayer can't parse that layout (M0). Usually one part (`recording.mp4`); otherwise `part1.mp4`, `part2.mp4`, …
2. Validate each part with ffprobe: tracks as expected, no picture or audio frame fewer than in the segments (ffmpeg leaves out what it can't read without an error), duration within 2 % or 1 s of the runs' summed lengths. A run is as long as its longest track, and the next one starts after that, so no track overlaps itself (reconnect gaps are closed, so wall-clock time doesn't apply).
3. ffprobe lists the file's packets with their decode times and byte positions; a fragment's samples lie together, and its `moof` between them and the last fragment's, so the fragments' offsets follow (Go reads only the sizes of the first two boxes, where the init section ends). Go groups keyframe fragments into segments of about 6 s and writes `index.m3u8` (VOD, `EXT-X-BYTERANGE`, `EXT-X-MAP` per part covering `ftyp`+`moov`, `EXT-X-DISCONTINUITY` between parts, `EXT-X-ENDLIST`). ffmpeg's `single_file` HLS output isn't used: VLC can't seek in it (M0).
4. Subtitles (decision 56), if a run has any: per part and track a WebVTT file on the part's time (`recording.de.vtt`, `part1.de.vtt`; a second one in the same language is `.de.2.vtt`), per track a playlist (`subtitles.de.m3u8`), and `master.m3u8` with these and `index.m3u8`, all off by default (`DEFAULT=NO,AUTOSELECT=YES`). Texts that the channel cut in two or sent twice are put together. If that fails, the recording is finished without them.
5. Write to temporary names, fsync, rename. **Commit point:** the rename of `index.m3u8`, followed by the database transition to the final status in one transaction. Recovery (§6.6) treats a recording as finalized only after both.
6. Delete `runs/` only after validation **and** once no session that plays them is open (checked every minute, at most 24 h, §7.1). Until then those sessions keep the segment playlist (with `EXT-X-ENDLIST` appended); new sessions get `index.m3u8`.
7. Thumbnail (JPEG, 640 wide, at about 10 % of the duration) after the commit point and the database transition; a failure is only logged, and a restart tries again.

On-disk layout per recording: `/recordings/<yyyy>/<channel> - <title> - <date> <time> [<short id>]/` with `recording.mp4` (or parts), `index.m3u8`, `thumbnail.jpg`, the subtitles and `master.m3u8` if there are any, `recording.json` (metadata snapshot, so the folder is self-describing). The name is sanitised, and has at most 143 bytes (the limit of encrypted folders on some NAS); the short id is the end of the recording's id. The database stores the relative path.

### 6.5 Following the guide

A recording created from a programme stores its snapshot and `follow_guide = true`. After every guide refresh and until the effective end: compare what the channel has now within ±3 h of the original start with what it had when the recording was booked. Both are laid side by side in order, so that as much as possible fits: the same episode if it can be recognised, otherwise the same title, unless its episode number differs (decision 57). Where the programme ends up is where it is now. Two equally good places count as ambiguous: keep the last known times, event `guide_ambiguous`. If found and the times differ, move start and end (event `moved_by_guide` with old and new times). Once capture is running the end may only move later. No match: keep the last known times. Moves that create conflicts follow §6.1. While a guide-following recording is pending or running, its guide is refreshed more often: 30 minutes before the effective start and before the effective end, and every 30 minutes in between, never more often than `refresh.guide_min` (default 15 min) per guide. While capture is running, a programme that starts at the known end of this one or later is a repeat, not the same one. A recording never gets longer than `max_duration`.

### 6.6 Restart recovery

There are no timers to rebuild: the loop finds what isn't `done` (§5) and goes on with it. `recording` → new run (the downtime is a gap), unless its time is over: then it's `ending`. `ending` and `joining` → start capture once more with its past end, which repairs the runs, ends the live playlist and judges again; then run the finalizer again, which only reads the runs. `pending` → the finalizer, at once. `tidying` and `deleting` → what is left of it. Before that, each recording's folder is reconciled with the database: run manifests are the truth for captured media (unlisted segments are deleted), temporary files are removed, and a folder whose `index.m3u8` exists but whose recording isn't `tidying` yet repeats the database transition. Playback sessions are in memory in M1 and end with a restart; clients ask for a new one (`POST …/playback`), which they do anyway after a 404. A `scheduled` recording whose window passed while the recorder was down → `failed`, reason `missed`. Missed time is never reported as recorded. If a recording's folder is missing (a network disk that isn't there yet), it's waited for up to an hour; then the recording is `failed` with `internal`. If its window is still open, it's waited for only 5 minutes; then capture goes on in a new folder. Only one server can use a data folder: it holds a lock there.

### 6.7 Series rules

A rule books the episodes of a show on a channel (decision 58). The loop looks at all rules, the oldest first, when the guide, a recording or a rule has changed. For each it reads the channel's guide, finds the showings that were dealt with before (as in §6.5), and decides on those that haven't begun:

| | |
|---|---|
| booked already | stays |
| skipped by somebody | not recorded |
| not at the rule's time and day | not recorded |
| the same episode was recorded whole, is booked or was skipped | not recorded, unless the rule takes repeats |
| a long evening show that nothing tells apart, more than 90 min from its time | not recorded, unless the rule takes repeats |
| no room, or 800 recordings are scheduled | not recorded for now; looked at again after every change |
| anything else | booked, or joined to the recording that exists |

If a person's booking has no room, bookings that only series want give way, the youngest rule's first, but only if it fits then. If something goes wrong with the rules, it's logged and tried again; recordings aren't affected.

## 7. API

Contract first: `api/openapi.yaml` (OpenAPI 3.1), validated in CI; handlers on `net/http` routing. JSON; errors as RFC 9457 problem details with a stable `code` extension (decision 23); cursor pagination with stable order; ETags on lists. Clients that see `capabilities.events` follow `GET /api/v1/events` (server-sent events, decision 48); others poll.

| Method | Path | Notes |
|---|---|---|
| GET | `/healthz`, `/readyz` | No auth, no secrets. Ready = database and media root usable. |
| GET | `/api/v1/info` | Version, server id, name, `public_url`, exposure, capabilities (`sources: ["m3u"]`, `protocols: ["ts","hls"]`, `watch_while_recording: true`, `record_now: true`, `events: true`, `series: true`), limits, who is asking (`person`) and whether everybody has their own recordings (`separate`). Nothing advertised before it works. |
| GET | `/api/v1/events` | Server-sent events (decision 48): `reset` first, then `recording` (as the list shows it to this caller) and `recording_removed` (`{"id"}`), and for series rules `series` and `series_removed`: also when what a rule has ahead changes. `Last-Event-ID` resumes from the last 1,024 changes; an id from before a restart, or too old, gets `reset`. With `separate`, only one's own and shared recordings. A capture's duration and bytes alone are no event. The feed is only in memory: a change raises a counter, nothing is written for it. At most 64 channels; a revoked device's channel ends. |
| POST | `/api/v1/pair` | `{code, device_name, person_name}` → `{device_id, token, person}`. Unauthenticated, as is `/proof`. Rate-limited. A name that somebody has needs a code from them or from the recorder (§8.1), otherwise `409 person_taken`. |
| POST | `/api/v1/proof` | `{device_id, nonce}` → `{server_id, proof, revoked}`: the recorder proves it knows the device's token, before the device sends it to an address in plain HTTP (decision 35). No token; an unknown device is `404 device_unknown` and counts as a failure. |
| POST | `/api/v1/pairing-codes` | An authenticated client asks for a code to pair another device ("add device"). |
| GET, DELETE | `/api/v1/devices`, `/api/v1/devices/{id}` | List and revoke. |
| POST, GET | `/api/v1/playlists` | Add `{name, url, guide_url?, client_ref?, connection_limit?}` → 201, first refresh runs asynchronously; a known `client_ref` → 200, updated; an address that somebody else has added → 200, and both have it. At most 100 (`409 limit_reached`). The list has the caller's own playlists (the admin: all), with redacted URLs and, for playlist and guide, the `state` of the refresh: `pending`, `ok`, `failed` or `none`. |
| GET, PATCH, DELETE | `/api/v1/playlists/{id}` | `PATCH` of the address, the guide or the limit applies to everybody who has the playlist. `DELETE`: the caller doesn't have it any more; for the last one (or the admin) it's gone, and with scheduled or running recordings on its channels → `409` listing them. |
| POST | `/api/v1/playlists/{id}/refresh` | 202. |
| GET | `/api/v1/channels?playlist=`, `/api/v1/channels/{id}` | Of the caller's playlists. tvg_id, name, number, group, logo, position, gone_at. Ordered by id. Never the stream URL. |
| GET | `/api/v1/guide?channel=&from=&to=` | Programmes overlapping the range, bounded (≤ 48 h per request; default now to +6 h; up to 100 `channel` parameters, none means all). |
| POST | `/api/v1/recordings` | `Idempotency-Key` header. Body: `channel_id`, and one of: `programme {start, title}` (copies the guide entry; `follow_guide` defaults to true); `start_at`/`end_at` (+ optional `title`); or `now: true` with optional `duration_seconds` or `end_at` (record now, §6.1). Optional padding. 201 with the effective window, or 409 for conflicts and for reused keys with a different payload. The same key with the same booking → 200 with the recording as it is now; if that was deleted → 409. A refused booking leaves no key behind. A programme that is being recorded already → 200 with that recording (§6.1). |
| GET | `/api/v1/recordings` | Filters `status` (repeatable), `channel`, `mine`; cursor. Each has `mine`, `people` and `series` (`[{id, title}]`, a list, as two rules can want the same programme). In the order they were booked. |
| GET, PATCH, DELETE | `/api/v1/recordings/{id}` | `GET` includes events, parts, `apple_playable`, `playback_available`, the `phase` (§5), `video_file` (`making`, `waiting` with a reason, `ready`) and `actions`: what can be done now (`edit`, `extend`, `cancel`, `delete`, `play`). `PATCH`: title, padding, times while `scheduled` (new times end following the guide); only a later end while `recording`. `DELETE`: 204, or 202 with the recording as `deleting` if its files can't be deleted yet. |
| POST | `/api/v1/recordings/{id}/cancel` | §5. |
| GET | `/api/v1/recordings/{id}/thumbnail` | 404 until available. |
| POST | `/api/v1/recordings/{id}/playback` | → `{url, expires_at, format: "hls", live, position_seconds}` (§7.1). |
| PUT | `/api/v1/recordings/{id}/position` | `{seconds}` → 204. How far the caller's person has watched it (decision 55); 0 forgets it. |
| POST | `/api/v1/series` | A series rule (§6.7): `{channel_id, programme: {start, title}, time_zone, family?, time?: {at: "18:30", days?: ["sat"]}, repeats?}`, optional padding. 201 with what it has booked; the same rule again → 200; at most 200 (`409 limit_reached`). |
| GET | `/api/v1/series` | Cursor; oldest first. Each has `scheduled`, how many recordings it has ahead, and `next_start`. |
| GET, PATCH, DELETE | `/api/v1/series/{id}` | `GET` includes `guide_until` and `showings`: each showing ahead with the `reason` why it's recorded or not. `PATCH`: title, `time` (`null`: any time), `repeats`, padding. `DELETE`: 204; recordings stay, bookings that nobody made by hand are called off. |
| PUT | `/api/v1/series/{id}/showings` | `{start, title, record}` → 204. One showing after all, as if booked by hand (409 if there's no room), or not. |

### 7.1 Playback sessions

`url` is a path relative to the address the client used: `/media/s/<token>/index.m3u8`, or `master.m3u8` for a finished recording with subtitles. Every URI inside the playlists is relative, so segment and range requests carry the token without custom headers, which AVPlayer requires. The token is random (128 bit), scoped to one recording, valid 6 h, extended by each request and while a file is being sent, up to 24 h. Sessions also end when the recording is deleted and when the server restarts. A session that plays the segments ends 5 minutes after its last use (checked every minute) once the recording is finished, so the segments can be deleted (decision 50). While there is no `index.m3u8`, a session plays the segments (§6.3, `live` while the playlist grows), otherwise the finished files; it keeps to that until it ends. With nothing to play (yet) the answer is `409 invalid_state`. The same session serves `recording.mp4` (and parts) with Range support, for external players and downloads. AVPlayer sends only closed single ranges and merges adjacent ones (M0), so `http.ServeContent` suffices; live segments are fetched whole. Session tokens are never device tokens and are redacted in logs. Expired, or created by a token that has since been revoked → 404, also in the middle of a file (the connection is cut); these don't count as failed authentication (decision 30).

### 7.2 Discovery

Bonjour service `_fibre-recorder._tcp`, TXT `v=1`, `id=<server id>`, `name=<name>`, and `tls=1` if the server has its own certificate. No secrets. The instance is named `<name> [<last 8 of the id>]` and thereby unique; clients show `name`. IPv4 only, with `exposure = "lan"` only, and not if the server listens on loopback only (decision 31). Announced by the recorder itself, next to the system's own service on port 5353; if that's impossible, the recorder runs without. In Docker with bridge networking multicast usually doesn't reach the LAN; the docs cover `network_mode: host` and the manual address.

## 8. Security

### 8.1 Clients and exposure (decisions 8, 18)

- **Admin token:** read from `admin_token_file` (default `admin-token` in the data folder, mode 0600, generated on first start; a configured file, e.g. a Docker secret, is never generated). For the CLI and `curl`. Tokens start with `fra_` (admin) or `frd_` (device) (decision 23).
- **Device tokens:** 256 bit, only the hash stored, revocable. Same rights as the admin token in M1. Compared in constant time. A device token stands for one **paired client**, not one piece of hardware: Fibre Tuner pairs once per iCloud account and syncs the token to that account's devices, so `/devices` shows it as one entry (named by the app, e.g. "Fibre Tuner"), and revoking it signs out all synced devices at once. Playback sessions (§7.1) remember the token that created them; revoking the token ends its sessions.
- **People** (decision 34): each device token belongs to a person, and several can be the same one's. At pairing the client sends a `person_name`; capitals don't matter. A new name makes a new person. A known one is that person, if the code came from one of their devices or from the recorder itself (first start, `fibre-recorder pair`, admin token). `recording.separate` decides what people can do with each other's recordings:

  | | shared (default) | separate |
  |---|---|---|
  | see, play | all | own |
  | edit, cancel, delete | all; gone for everybody | own; if others want it too: only a later end while it's running, and delete leaves it to them |
  | conflicts | list everything in the way | list own, and count `others` |

  The admin token sees and may do everything in both.
- **Before the token goes out** (decision 35): a client proves an address it reaches by plain HTTP with `POST /api/v1/proof` first, so a device at the same address in another network never gets the token.
- **Pairing codes:** 6 digits, 5 minutes, single use, five wrong tries void the code. They exist on demand (`fibre-recorder pair`, or `POST /api/v1/pairing-codes`) and, with `exposure = "lan"` only, on first start while no device is paired (printed to the log, so a NAS user can read it in the container log). With `exposure = "internet"` there is no first-start code (decision 8, amended), and starting in that mode voids unused codes (decision 23).
- **Pair requests** (decision 51): a client without a token asks to be paired (`POST /api/v1/pair-requests`) and shows a six-digit number. Every paired client sees the request on the event channel and approves it by typing that number; the waiting client then gets its token. 10 minutes, at most 10 open and 3 per address, in memory only. With `exposure = "internet"` only if `pairing.requests_from_internet = true`.
- **`exposure = "lan"`** (default): plain HTTP allowed. Requests from public IP addresses are refused (safety net for accidental port forwarding), except from an IPv6 /64 the host is on itself: with IPv6, devices at home have global addresses in the home network's prefix (decision 18). The check uses the TCP peer address; Docker's port publishing on Linux keeps the client's address, and the docs say so.
- **`exposure = "internet"`**: refuses to start without TLS, either `tls.cert_file`/`tls.key_file` or `trusted_proxies` (a reverse proxy terminates TLS). With `trusted_proxies` the recorder becomes **proxy-only** (decision 18, amended): every request whose TCP peer isn't a listed proxy is refused with 403 (the one exception is `/healthz` from loopback, for the container health check), and proxied requests must carry `X-Forwarded-Proto: https`. The client address is the right-most `X-Forwarded-For` entry that isn't a trusted proxy (a proxied request without one is refused with 400); the proxy must overwrite, not append to, client-supplied forwarding headers (the docs show this for DSM). So a forgotten port mapping can't become a plain-HTTP route around the proxy. The compose sample for internet mode publishes the port on `127.0.0.1` only. On Synology: DSM's reverse proxy with its Let's Encrypt certificate for a DynDNS name. Built-in ACME is M2.
- **Reload:** `SIGHUP` validates the whole new configuration first; if it's invalid, the old one stays active and the error is logged.
- Both modes: failed authentication and pairing are limited to 10 per client address (IPv6 per /64) in 15 minutes, then 429 with `Retry-After`; each failure is logged as one line, `msg="authentication failed" client=<address>` (fail2ban-friendly). `exposure = "lan"` counts carrier-grade NAT addresses (100.64.0.0/10, e.g. Tailscale) as private. `public_url` in `/info` lets clients store both addresses; Fibre Tuner prefers the LAN address when reachable.

### 8.2 Sources (decisions 3, 11)

All outbound requests go through `egress`. Allowed by default: public addresses and private ones (RFC 1918, IPv6 ULA). Always refused: loopback, link-local (including `169.254.169.254` and `fe80::/10`), multicast, reserved and unspecified ranges, and the recorder's own interface addresses. Checked at connect time for every request, including redirects (max 5) and nested HLS playlists. `sources.allow_private = false` restricts to public addresses. Only `http` and `https`; `HTTP_PROXY` is ignored. ffmpeg reads HLS sources itself, but only through the recorder's proxy on `127.0.0.1` (plan "ffmpeg first", decision 1 and step 4): each ffmpeg process gets its own credentials in its environment, speaks plain HTTP to the proxy only (`-protocol_whitelist http,tcp`) and never sees a source's address. The proxy serves it the master playlist Go chose, and rewrites every playlist it hands on so that each address in it is one of the proxy's own; it makes every request with the egress client, so the policy, TLS with checked certificates, the redirect rules, the size caps and the channel's headers apply to each playlist reload and segment. Anything else ffmpeg asks for is refused. The exact ranges, the timeouts and the size caps are in decision 24; carrier-grade NAT (`100.64.0.0/10`, e.g. Tailscale) counts as private, as in §8.1.

### 8.3 Other

Request body, playlist (default 20 MB), guide (default 200 MB, streamed) and HLS playlist sizes are capped. Paths are built from ids and sanitised names only; symlinks out of `/recordings` are refused. ffmpeg runs with argument arrays, never a shell. Logs redact tokens, session paths and playlist/stream/guide URLs. Errors are redacted at the source: the egress layer (F3) wraps every fetch error with a redacted URL (Go's `*url.Error` would otherwise carry the full address), and stored `last_error` fields and events only ever receive these wrapped errors. Tests check logs, API responses and stored events for planted secrets. The reverse-proxy docs turn off access logging for `/media/` (session tokens are in the path). The container runs non-root, read-only root filesystem, no capabilities, `no-new-privileges`. The docs include a threat model.

## 9. Configuration (decision 15)

Precedence: built-in defaults < `fibre-recorder.toml` < environment < flags. Every key has an environment variable: upper-case, `_` between levels, prefix `FIBRE_RECORDER_` (e.g. `FIBRE_RECORDER_RECORDING_MAX_CONCURRENT=3`). The file is read at start; `SIGHUP` reloads it (listen address and paths need a restart). Unknown keys are an error at start, so typos don't pass silently.

Default location: `/config/fibre-recorder.toml` in Docker, `~/Library/Application Support/Fibre Recorder/fibre-recorder.toml` on the Mac, `--config` to override. If missing, it is written on first start like this:

```toml
# Fibre Recorder configuration.
# Every option is listed with its default value. Remove the leading "# " to change one.

# listen = ":8080"
# name = ""                    # shown to clients; default: host name
# exposure = "lan"             # "lan" or "internet" (internet needs [tls] or trusted_proxies)
# public_url = ""              # e.g. "https://tv.example.invalid", reported to clients
# trusted_proxies = []         # e.g. ["192.168.1.2/32"]
# admin_token_file = ""        # default: admin-token in the data folder, made on first start

[paths]
# data = "/config"             # database, tokens, backups
# recordings = "/recordings"

[recording]
# max_concurrent = 2
# padding_before = "2m"
# padding_after = "10m"
# max_duration = "12h"
# now_without_guide = "1h"     # "record now" when the guide has nothing on air and the client gave no range
# gap_tolerance = "10s"        # more missing time than this makes a recording "partial"
# disk_reserve = "2GB"
# separate = false             # true: everybody who pairs sees only their own recordings

[sources]
# allow_private = true         # record from LAN sources (TVHeadend, SAT>IP, ...)
# max_height = 1080            # HLS with several qualities: the best one up to this picture height; 0 = no limit

[refresh]
# playlists = "24h"
# guide = "6h"
# guide_min = "15m"            # extra refreshes around guide-following recordings never come closer than this

[tls]
# cert_file = ""
# key_file = ""

[transcode]
# video = "off"                # later milestone

[backup]
# keep = 7                     # daily database snapshots in <data>/backups
```

## 10. Deployment

### 10.1 Docker (decision 17)

Multi-stage build; runtime on Alpine with its `ffmpeg` package (decision 54); `linux/amd64` and `linux/arm64`. Runs as a non-root user by default, honours `user:`. **The port is configurable** (decision 21): the server listens on `listen` (default `:8080`, also `FIBRE_RECORDER_LISTEN`). With `network_mode: host` (the default in `compose.yaml`), `FIBRE_RECORDER_LISTEN` sets it, because the container's port is the host's; with bridge networking, change the host side of the port mapping (`"0.0.0.0:18080:8080"`). Bonjour advertises the port actually listened on. The image's health check runs `fibre-recorder healthcheck`, which reads the same configuration and calls `/healthz` on the configured port, so changing the port never breaks it. Graceful shutdown on SIGTERM, bounded at 30 s: stop admitting work, close capture pipes, give ffmpeg 10 s then SIGTERM and SIGKILL (§6.3), write run manifests, close the database. Running recordings resume on start if their window is still open. The compose file sets `stop_grace_period: 45s` so Docker's default 10 s doesn't cut this short. Volumes: `/config` (config, database, admin token, backups) and `/recordings`.

`compose.yaml` in the repository is the reference. It uses the host's network (decision 32): Bonjour needs it, and with a bridge the server doesn't always see the client's real address. It also has the user's UID:GID, a read-only root file system, no capabilities, and `stop_grace_period: 45s`.

Backups: back up `/config` with any file-level tool (Hyper Backup, rsync). The live database is not copied by itself; the daily snapshot in `/config/backups` (SQLite online backup) is the consistent copy, and `fibre-recorder backup` makes one on demand. Restore: stop, replace the database with a snapshot, start. Migrations run on start after an automatic snapshot; a failed migration leaves the old database untouched.

### 10.2 Mac

Universal binary, Developer ID signed and notarised. Homebrew tap: `brew install ralph/fibre-recorder/fibre-recorder` (tap repository `ralph/homebrew-fibre-recorder`) (depends on `ffmpeg`), `brew services start fibre-recorder` runs it under launchd. Data: `~/Library/Application Support/Fibre Recorder`; recordings default to `~/Movies/Fibre Recorder`.

### 10.3 Linux binary

Tarballs for `amd64` and `arm64`. Needs `ffmpeg` and `ffprobe` on `PATH` (checked at start with a clear error). ffmpeg 9.1 or later (checked at start too; decision 43). The systemd unit is in the archive.

## 11. Releases (decision 16)

GitHub Actions on a protected SemVer tag `vX.Y.Z` on `main`: buildx for the images, GoReleaser for the archives (decision 32). CI gates run first. A prerelease works without the secrets, with its image on GHCR only and an unsigned Mac binary; a stable one needs all of them. Outputs:

- Docker images for both architectures, pushed to **Docker Hub** (`OWNER/fibre-recorder`) and **GHCR** (`ghcr.io/ralph/fibre-recorder`): tag `X.Y.Z`, and `X.Y`, `X` and `latest` for the highest stable version only. Prereleases get their exact tag, on GHCR only. SBOM and provenance attestations.
- GitHub Release with Linux `amd64`/`arm64` and macOS universal archives, `checksums.txt`, `compose.yaml`, `openapi.yaml`, and generated release notes with the image's digest.
- Homebrew tap formula update (highest stable version only).

Secrets (GitHub only): Docker Hub user and access token, Developer ID certificate and password, App Store Connect API key for notarisation, a tap deploy key. `OWNER` placeholders stay until the public repository exists; the first public release waits for open-sourcing.

CI on pull requests and `main`: `gofmt`, `go vet`, `staticcheck`, tests with `-race`, fuzz seeds, OpenAPI validation, Docker build for both architectures (no push), `govulncheck`, pinned action SHAs, no secrets on pull-request workflows.

## 12. Testing

CI never contacts real channels. All media comes from ffmpeg test patterns generated in the test setup.

- **Unit:** M3U and XMLTV parsers (table tests, fuzzing); channel id stability across refreshes; egress policy (fake resolver: rebinding, redirect chains, every blocked range, IPv6); config precedence and unknown keys; scheduler and guide-follow with a fake clock; conflict rules; state transitions; byte-range index writer; log redaction.
- **Integration (real ffmpeg):** a local test server providing a TS relay that joins mid-stream and live HLS with TS and fMP4 segments, in the codec variants from Fibre Tuner's TS spike (H.264+AAC, AC-3, E-AC-3, MP2, MPEG-2+MP2, HEVC). Fault injection: connection drop, stall, format change mid-recording, fake low disk, kill and restart mid-capture and mid-finalize. Assertions: state, events, ffprobe of the parts, a valid index, seeking positions.
- **API end-to-end:** `httptest` against the OpenAPI contract, including auth on every media path, session expiry, idempotency, pagination, exposure modes.
- **Manual device checks** (written test plan, results recorded): AVPlayer on iPhone, iPad, Mac and Apple TV: play, seek, cross a discontinuity, watch while recording through finalize, session expiry. Docker on a Synology (amd64 and arm64 where available), the Mac binary under launchd. Untested platforms are listed as untested.

## 13. Milestones

| | Content | Done when |
|---|---|---|
| **M0 spike** | Byte-range fMP4 index with a discontinuity on a real Apple TV and iPhone; the EVENT-to-index switch during playback; ffmpeg pipe remux of the TS and HLS fixtures. | Go/no-go recorded for decision 4. **Done: GO** ([findings](../research/2026-12-13-m0-spike.md)). |
| **M1** | Everything in this spec, plus the Fibre Tuner side (§15) in a TestFlight build. | Acceptance in §14 passes, including its device steps with the real Fibre Tuner builds; a tag produces images on Docker Hub and GHCR, binaries and a GitHub Release. |
| **M2** | Series rules and time-based repeats; WebVTT subtitles from HLS; DASH input; built-in Let's Encrypt; server-sent events; optional video transcoding (off by default). | |
| **M3** | DVB-I source resolver (service lists, locators refreshed near capture time); Windows build. | |
| **M4** | Live gateway and timeshift (handover). | |

## 14. M1 acceptance

1. Add a synthetic playlist and guide; channels and programmes appear; a refresh keeps channel ids.
2. Schedule two overlapping recordings from the guide; a third returns `409` with both listed.
3. Move a programme in the guide; the recording follows; a running recording's end only moves later.
4. Record now: without a range it records until the programme's end plus padding and follows an overrun; with `duration_seconds` 1800 and 14400 it stops after exactly 30 min and 4 h; with no guide entry it records `now_without_guide`.
5. Restart the container before and during capture and during finalize; states and media are correct, downtime appears as a gap.
6. Broken source, stall, format change, low disk, missed start: each gives the documented status and reason.
7. Watch while recording from the beginning, through finalize, on AVPlayer.
8. Completed recordings: one `recording.mp4` that plays in VLC and QuickTime, and an index AVPlayer plays and seeks.
9. MP2 audio arrives as AAC; an MPEG-2 recording is kept with `apple_playable: false`.
10. Every media path refuses requests without a valid session; tokens and URLs never appear in logs.
11. Egress refuses loopback, link-local and metadata targets, including via redirects, nested playlists and rebinding; `allow_private = false` refuses LAN sources.
12. `exposure = "lan"` refuses public clients; `exposure = "internet"` refuses to start without TLS and works behind a reverse proxy.
13. Pairing: code on first start, code on demand, expiry, five-try limit, revoke. Two people: shared, both see everything; with `separate`, each only their own, and one capture for a programme both booked.
14. `compose.yaml` runs as-is on amd64 and arm64 with host-mounted `/config` and `/recordings`; snapshots appear in `/config/backups`.
15. The Mac build installs via Homebrew and runs under launchd.
16. With Fibre Tuner on an iPhone and an Apple TV: pair, schedule from the guide, record now, watch while recording (with a scrubber), seek, and reach the end of a finished recording without an error.
17. Internet mode behind the DSM reverse proxy: requests that bypass the proxy get 403; revoking the device token ends its playback sessions; stopping the container mid-capture and starting it again resumes the recording.

## 15. Fibre Tuner side (separate spec in the app repository)

Not part of this repository; listed so the API serves it. Pair (Bonjour or address, then code and a name); sync the recorder's LAN address, public address and device token across the user's devices through the app's encrypted CloudKit path; push the user's playlists with `client_ref`; map channels by tvg-id, then name; a record action in the guide and the player, where the player offers record now with "until the end of the programme" first and fixed lengths (30 min, 1 h, 2 h, 4 h) after it; a Recordings list with states and events, and a filter for one's own; playback through sessions in a recording player mode: a scrubber also for the growing EVENT playlist, and a clean end of playback where today's live player reports a stream error (M0 findings §4). Recording controls appear only once a recorder is paired, so nothing changes for users without one. App Review guideline 5.2.3 is a known risk: the review notes must state that recording happens on the user's own server from sources the user added, and the app only schedules and plays.

## 16. Open questions

- License: MIT proposed (handover); confirm before the public release.
- Docker Hub namespace for the public images (`OWNER` placeholder until then). The GitHub owner is `ralph`.
- Default HLS variant choice (§6.2): built as highest bandwidth ≤ 1080p with the `sources.max_height` setting (decision 26c); confirm the default before the first release.
