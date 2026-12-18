# Event sourcing with NATS JetStream: concept

> **Replaced by decision 49 (18 December 2026).** This was built as rc.13 and then taken back: the recorder runs on SQLite again. Why: [`../research/2026-12-17-nats-before-after.md`](../research/2026-12-17-nats-before-after.md). What came next: [`../plans/2026-12-18-back-to-sqlite.md`](../plans/2026-12-18-back-to-sqlite.md). The text below is kept as it was.

Status: concept, 17 December 2026. The owner answered the open questions the same day (§15). The spike (§13, step 0)
ran on a NAS the same day and says go, with one change: a command's events about one thing go into one message, not
into an atomic batch ([`../research/2026-12-17-nats-spike.md`](../research/2026-12-17-nats-spike.md)). The owner asked, out of interest, whether
the recorder could keep its state as events in NATS JetStream, with the NATS server compiled into the binary. Nothing
is released yet, so the API may change too. This document says where event sourcing fits, where it doesn't, and how
the recorder would look with it. Versions and measurements are from 17 December 2026: nats-server 2.15.4, nats.go
1.56.0, Go 1.27.5.

## 1. Short answer

Yes for the recordings, the people and their devices. No for the guide, the media and the secrets.

The recorder already thinks in events. A recording moves through twelve steps (spec §5, `internal/scheduler/state.go`)
and keeps a list of what happened (`recording_events`: `scheduled`, `moved_by_guide`, `started`, `gap`, `stopped`,
`finished` and so on). Event sourcing turns that list into the truth: the current state of a recording is what its
events add up to, and nothing else is stored for it.

One thing changes on the way: **a wish is not an event.** "Record the programme on air for 30 minutes" and "cancel
that recording" are *commands*. A command can be refused: two other recordings are already running, the programme
is over, the recording has nothing to cancel. Only what the recorder accepts becomes an *event*, in the past tense
and with every value worked out: "recording booked, channel X, 20:13 to 20:43, programme Y, padding 0". When the
events are read again, after a restart or in a test, nothing asks the guide or the clock a second time. The answer
is the same as it was.

| | Command (asked) | Event (happened) |
|---|---|---|
| Tense | "record", "cancel" | "booked", "cancelled" |
| Can fail | yes: `409`, `422` | no, it's a fact |
| Stored | no | yes, forever (or until the recording is deleted, §8) |
| Values | as the client sent them | as the recorder worked them out |

## 2. What fits and what doesn't

| Data | As events? | Why |
|---|---|---|
| Recordings: booking, changes, guide moves, start, runs, gaps, end, verdict, files, deletion | **yes** | A real lifecycle with few writes, and its history is worth keeping: it explains a `partial` |
| People, devices (paired, renamed, revoked) | **yes** | Few writes; who did what is useful |
| Who has which playlist, its name, its connection limit | no, for now | Few writes, but the library's queries join them to know who sees which channels; they move with the library (§10, decision 47) |
| Playlist and guide addresses | no | They are secrets (spec §2) and must be gone when the playlist is deleted. A key-value bucket, deleted with the playlist (§8) |
| Channels, programmes | no | A copy of what the playlist and the guide say, replaced wholesale on every refresh, up to hundreds of thousands of rows. Nothing happens to them that a person did |
| Capture progress (every 5 s), segments | no | The run manifests (`run.json`) stay the truth for media, as now. Only milestones become events: a run started, a gap, a new part |
| Pairing codes, playback sessions | no | Short-lived. Both stay in the server's memory (decision 47) |
| Idempotency keys | with the bookings | They ride on `booked` and `wanted` and count 24 h (decision 46e) |

## 3. Architecture

```text
Fibre Tuner · curl
   │ REST /api/v1 · SSE /api/v1/events (new)
   ▼
  api ──command──► decide(state, command, now) ──events──► JetStream stream RECORDER
   ▲                        ▲                                       │
   │ reads                  │ state                                 │ ordered consumer
   │                        │                                       ▼
   └──────────────── projections (in memory) ◄──────────── evolve(state, event)
                            │
                            ▼ due work
                       reactor (today's scheduler loop)
                            │ commands: start, end, captured, files made, …
                            ▼
                  capture jobs (recorder) · finalizer · eraser
```

- **The NATS server runs inside the process,** with JetStream and no network listener (`DontListen`, and
  `nats.InProcessServer` for the connection, since server 2.9), and without signal handlers of its own (`NoSigs`):
  the recorder talks to it in-process. Nothing new is reachable from outside, so the exposure rules (spec §8.1) don't change. Its files go to
  `<data>/events`, next to the database.
- **One stream, `RECORDER`,** holds every event (§4).
- **decide and evolve are pure functions.** `decide(state, command, now)` returns the events or an error;
  `evolve(state, event)` returns the next state. What comes from outside is part of the command: the programme the
  guide has now, what a capture came to, whether the files could be made. So `decide` never reads the guide, the
  disk or the clock itself. The twelve steps of spec §5 become events one to one, and the test
  that compares the spec's table with the code stays.
- **Projections** are the read side: the recordings, people and devices as the API shows them, built in memory from
  the stream at start and kept current by an ordered consumer. The API reads only these.
- **A command** goes: API → load the state from the projection → `decide` → append the events, expecting the
  stream's last sequence to be the one the state was built from (`Nats-Expected-Last-Sequence`) → wait until the projection has applied them →
  answer. If another write came first, the append is refused and the command runs again on the newer state. So a
  client reads its own writes, as now.
- **The reactor** is today's scheduler loop. "The database is the only truth" becomes "the stream is the only truth";
  the rest stays: it looks at the projection when something changed, when something is due and every 30 s, and
  sends commands (`start`, `end`, `block`, `fail`, …). It starts capture jobs and the finalizer, and turns what they
  report into commands too. Restart recovery (spec §6.6) is the same path: read the stream, compare with the folders,
  go on.
- **`recorder`, `finalize`, `library`, `egress`, `playback` and the ffmpeg pipeline don't change.** `recorder`
  already knows no database and reports events to its caller (decision 27).

### Why one writer is enough

A booking must look at all other recordings: `max_concurrent`, connection limits, conflicts, the same programme
booked twice (spec §6.1). So the unit of consistency is the whole schedule, not one recording. With one process and
a few writes a minute, one writer for the whole stream is simplest: every append expects the stream's last sequence
(`Nats-Expected-Last-Sequence`). A refused append costs one more `decide`, which takes microseconds.

**One message per command and thing.** A command's events about one recording (or person, device, playlist) go
into one message, so they are stored all together or not at all. A message is never about two things: deleting a
recording purges its messages (§8), and a message that also held a neighbour's events would take them along (Codex's
review of step 1). So a booking that takes padding from a neighbour writes `booked` for the one, and the reactor
writes `planned` for the other in a message of its own right after. If the recorder stops in between, nothing is
lost: the windows follow from the bookings and the limits, and the reactor works them out again on its next pass.
JetStream's atomic batches (server 2.12, ADR-50) could join the two messages, but on the NAS each batch took 0.8 s,
also with two events, also with syncing every 2 minutes: the server stages every batch in a file store of its own
and syncs it (spike, §13).

Considered: a check per recording (`Nats-Expected-Last-Subject-Sequence-Subject` with `fr.recording.<id>.>`, server
2.11). It would let two recordings change at once, but a booking depends on all of them, so it would check too
little.

## 4. Stream and subjects

Stream `RECORDER`: file storage; limits retention without limits (no `MaxAge`, `MaxMsgs`, `MaxBytes`; any number
per subject), so nothing expires; `DiscardNew`, so a full disk refuses a write instead of dropping old events;
`DenyDelete` (no single message is deleted). Purging stays allowed, for deleted recordings
(§8): `DenyPurge` can't be turned off again once on. Message TTLs, delete markers, rollups and schedules stay off:
each of them turns rollups on or allows purges by itself. Synced to disk as configured (§9).

| Subject | Example |
|---|---|
| `fr.recording.<id>.<event>` | `fr.recording.01J….booked` |
| `fr.person.<id>.<event>` | `fr.person.01J….named` |
| `fr.device.<id>.<event>` | `fr.device.01J….revoked` |
| `fr.playlist.<id>.<event>` | `fr.playlist.01J….added` |

A message is named after its first event: the subject's kind lets a reader filter
(`fr.recording.*.finished` for "tell me when something is done"); the id lets one recording's history be read and
purged on its own.

Each message: a JSON body with `at` (the recorder's clock, not the server's timestamp, so tests with a fake clock
work) and `events`, a list of one or more, each with its kind, the id of what it is about (the same for all), and
its fields; headers `Nats-Msg-Id` (the command's id), `Fr-Version` (the body's schema version) and `Fr-By` (the
person, or `recorder`). A neighbour's events may name a purged recording (`conflict` with its id); the projection
ignores ids it doesn't know.

## 5. Events of a recording

From today's steps and event kinds (spec §4, §5):

| Event | Today | Carries |
|---|---|---|
| `booked` | step: created, event `scheduled` | origin, channel and its name, programme snapshot, asked window, padding, effective window, `follow_guide`, person |
| `wanted` / `unwanted` | `recording_people` | another person books the same programme (decision 34d), or leaves it |
| `changed` | `changed` | padding and times |
| `renamed` | | title |
| `moved_by_guide`, `guide_seen` | `moved_by_guide`; `guide_seen` shows as `guide_ambiguous` when the guide has the programme twice | old and new times, where the guide has the programme, whether it's ambiguous |
| `planned` | effective window, `conflict` | effective window after padding gives way, and the neighbours; only when it changes |
| `blocked`, `unblocked` | steps `block`, `unblock` | the recordings in the way |
| `began` | step `start` | whether it waited, its folder. Not `started`: that is the recorder's, when media come |
| `late_start` | same | seconds late |
| `started`, `reconnected`, `gap`, `part_started`, `audio_converted`, `track_skipped` | same | as today: the recorder's events, with `at` (when the recorder saw it) and `detail` |
| `media` | progress, every 5 s | the tracks, whenever they change. Duration and bytes stay in memory |
| `ended`, `stopped` | steps `end`, `stop` | by whom (stop) |
| `captured` | step `capture` | outcome, reasons, tracks, duration, bytes, missing time |
| `deferred` | step `defer`, `mp4_pending` | reason, next try |
| `finished` | same | reasons: it shows its outcome from now on |
| `made` | step `join` | parts, duration, bytes |
| `tidied` | step `tidy` | |
| `failed`, `cancelled` | steps `fail`, `cancel` | reason |
| `deleting`, `deleted` | step `delete` | then the subject is purged (§8) |

The API shows its own kinds, as before (decision 46): `booked` as `scheduled`, `deferred` as `mp4_pending`, a
`planned` or `blocked` with others in the way as `conflict`. What only the scheduler needs (`began`, `ended`,
`media`, `captured`, `made`, `tidied`, `deleting`, `deleted`, …) it doesn't show.

What a stream can repeat all night (`gap`, `reconnected`) stops at 500 per recording, as now: `decide` refuses more.
A unit whose commits may be written in part (an append or the wait for the follower failed) makes the next one wait
until the projection has what the stream has, before it decides. A job that tries again and finds its step taken
knows that the try before was written. Deleted recordings' events are purged beside the scheduler's pass, not in
it: a purge waits for a running backup.

## 6. Time

The clock stays the only source of time, and every event carries its `at`. What is due follows from the projection,
as today (`connects()`, the effective start and end); the reactor sets one timer for the earliest.

JetStream can also hold a message back until a time (`Nats-Schedule: @at …`, server 2.12; cron and intervals since
2.14, ADR-51), so "start at 20:15" could be a scheduled message. Not that: a booking moves with the guide, can be
cancelled, and the clock can jump. A timer worked out from the state again on every change handles all three the
same way; a scheduled message would have to be found and withdrawn each time. A schedule that was due while the
recorder was down fires at once on start, but so does the loop. And a stream with schedules turns rollups on and
allows purges, so it couldn't be the event log anyway.

"A recording whose time is over reads as `ending`" (spec §5) stays a rule of the projection.

## 7. API

Fibre Tuner already speaks the resource API (`/recordings`, `/playlists`, `/pair`, …), so it stays, and each write
maps onto a command:

| Request | Command |
|---|---|
| `POST /recordings` | `book` (or `want`, for the same programme) |
| `PATCH /recordings/{id}` | `change` |
| `POST /recordings/{id}/cancel` | `cancel` (or `stop`, while recording) |
| `DELETE /recordings/{id}` | `delete` (or `unwant`, in separate mode) |
| `POST /pair`, `DELETE /devices/{id}` | `pair`, `revoke` |
| `POST`, `PATCH`, `DELETE /playlists…` | `add`, `change`, `drop` |

What changes:

1. **New: `GET /api/v1/events`,** server-sent events (the spec has them for M2). Each carries a recording's state as
   the caller may see it (spec §8.1, `separate`), not the stream's raw events, with a stream position as its id;
   after a broken connection the client sends `Last-Event-ID` and gets the state of what changed since, or `reset`
   (load the list) when the server can't tell. Fibre Tuner stops polling the recordings list (decision 48).
2. **ETags are stream sequences.** A list or a recording is as new as the last event applied to it.
3. **Idempotency keys** move to a bucket with a 24 h time to live. JetStream's own duplicate check (`Nats-Msg-Id`)
   has a window of minutes and knows nothing about "the same booking with a different body", so it doesn't replace
   them.
4. Nothing else. A booking still answers `201` with the effective window, a conflict still `409`.

NATS itself is not offered to clients. Tokens, rate limits and the exposure rules stay where they are, in HTTP.

## 8. What must be deletable

An event log is meant to be kept; some of this data is not:

- **Addresses** of playlists and guides are secrets and never go into an event. They live in the bucket `secrets`,
  key = the playlist's id, and are deleted with the playlist. Events name the playlist by its id.
- **A deleted recording** is gone, metadata included (spec §5). Once its files are deleted, the recorder purges
  `fr.recording.<id>.>`. The stream keeps no trace of it.
- **Device tokens:** events carry only the hash, as the database does now.

## 9. Durability and operations

- **Syncing to disk is an option, after every write by default** (owner, 17 December 2026). The owner first chose
  every 2 minutes, JetStream's own default: these are TV recordings, and losing the last two minutes after a power
  cut would be acceptable. But with an interval the server syncs its state file on every tick, also when nothing was
  written (`syncBlocks` in nats-server 2.15.4), and on the NAS each such sync of an unchanged file still wrote to the
  disks (about three writes, btrfs): hard disks would never go to sleep. With `always` the disks are written only when
  something happens, a few times a day, at about 50 ms each. So `always` is the default, and an interval stays an
  option:

  ```toml
  [storage]
  # sync = "always"           # when events are surely on disk: after each, or every so often, e.g. "2m"
  ```

  What a power cut can lose with an interval, and what follows: a booking made in the last two minutes is gone (the
  app showed it as booked; it's no longer in the list). A recording that was running goes on from an older step: capture and
  finalize repair and judge again anyway (spec §6.6), so its files are kept and come out the same. A folder with
  media whose recording isn't in the stream any more is never deleted; the recorder logs it. Synadia recommends
  `always` for a single embedded server (their answer to Jepsen's test of 2.12.1). On the NAS of the spike an append
  took 52 ms with `always` and 0.14 ms without.
- **Limits:** without them the server may use 75 % of the memory and of the free disk. The recorder sets
  `JetStreamMaxMemory` and `JetStreamMaxStore`.
- **Backups** (step 2, decision 45): the daily copy of the database in `<data>/backups` gets a partner with the same
  time stamp, `fibre-recorder-<time>.events`: every stream, the buckets too, through JetStream's snapshot API (the
  archive format of server 2.15), spoken with `nats.go`. Copying the folder while the server runs isn't safe.
  `fibre-recorder restore` puts a pair back.
- **Commands next to the server** (`backup`, from step 3 `busy`, from step 4 `pair`) can't open the event log as
  they open the database: it lives in the server's process. They ask the server through a Unix socket in the data
  folder, `fibre-recorder.sock` (decision 45).
- **One server per data folder:** the existing lock stays and now matters more: JetStream doesn't lock its folder.
- **Debugging:** without SQL, the stream is read with the `nats` CLI. A flag such as `--debug-nats 127.0.0.1:4222`
  could open a local listener for that; off by default.
- **Size:** the binary grows by about 10.6 MB (a small test program: 5.9 MB, with the server and `nats.go` 16.5 MB,
  stripped). On the NAS of the spike the idle server took 19 MB, and started in 11 ms empty and in 0.2 s with
  100,000 events; reading them all took 1.1 s.

## 10. The library

Channels and programmes stay out of the log (§2). Two ways:

1. **They stay in SQLite** (recommended first). The library doesn't change, bookings read channels and the guide as
   now. Two stores, but each does what it's good at.
2. **They move to key-value buckets** (`channels`, `guide`: one key per channel and day), loaded into memory, and
   SQLite and `modernc.org/sqlite` go. One store, but the guide import, its staging and its queries would be written
   anew.

Decide on 2 after the recordings work on the stream.

## 11. What there is already

There are recordings on test installs (release candidates). Nothing is imported (owner, 17 December 2026): the
version with the stream starts fresh, and the release notes say so. Pairing again is needed, and playlists are added
again; old recording folders stay on disk with their `recording.json`, outside the recorder's list.

## 12. Tests

- `decide` and `evolve` are tested as "given these events, when this command, then these events, or this error". No
  database, no clock, no goroutines.
- The scheduler tests stay as behaviour tests with the fake clock, against an embedded server with memory storage.
- A test reads every event kind with every schema version there has been, so an old log stays readable.

## 13. Order

Each step is one pull request, as usual.

0. **Spike (thrown away), done 17 December 2026: go.** The embedded server on a NAS: memory, start time, appends with
   either sync setting, atomic batches, replaying 100,000 events, a purge, a snapshot and its restore
   ([`../research/2026-12-17-nats-spike.md`](../research/2026-12-17-nats-spike.md)).
1. `internal/events`: the embedded server, the stream, append with the expected sequence, the message envelope, the
   projection runner, the `storage.sync` setting, and the server in the app and in `/readyz`.
2. Backups of the stream: a snapshot next to the database's, also in `backup.sh`'s archive; `fibre-recorder restore`;
   the control socket for `fibre-recorder backup` (decision 45).
3. Recordings on the stream: the events of §5, `decide`/`evolve`, the reactor. The recording tables go. `busy` asks the
   server over the socket (decision 46).
4. People and devices: `joined`, `paired`, `seen`, `revoked`; one writer for the whole stream (`events.Writer`);
   pairing codes in memory, `fibre-recorder pair` over the socket. Playlist memberships and addresses stay with the
   library (decision 47).
5. `GET /api/v1/events`: recording state, `recording_removed`, `reset`, resume from the last 1,024 changes since
   the start (decision 48). Then Fibre Tuner uses it.
6. Maybe: the library in buckets, SQLite goes (§10). Not planned.

## 14. Costs

- **More to know.** SQLite is one file and SQL; JetStream is a server with streams, consumers and its own tools. For
  one process on one NAS we would use a small part of it.
- **Events are forever.** Every event kind, once written, must be readable in every later version. Fields can be
  added; changing their meaning needs a new version and an upcaster.
- **Projections are code.** Every query the API answers is a projection we write; there is no ad-hoc SQL.
- **Libraries:** Synadia Labs' `rita` is an event-sourcing toolkit on JetStream, but "under heavy development, breaking
  changes". `decide`, `evolve` and the append are little code, so we write them.
- **What it buys:** the full history of every recording, live updates for the app almost for free, `decide` tests
  without a database, and the components talking through subjects, so a capture worker could later run on another
  machine (NATS leaf nodes) without a new protocol. None of these is needed for M1.

## 15. The owner's answers (17 December 2026)

1. Recordings, people and devices first; the library stays in SQLite (§10).
2. The server-sent events come with it (step 5).
3. Start fresh, no importer (§11).
4. A spike first (step 0).
5. Syncing to disk is configurable (§9). First every 2 minutes by default; then, because an interval keeps hard disks
   awake, after every write.
