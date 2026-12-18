# NATS JetStream: before and after (rc.12 against rc.13)

Measured on 17 December 2026, written up in full on 18 December 2026.

**The question.** Keep the event log on NATS JetStream (decisions 44 to 48), or go back to SQLite as the only store (rc.12)?

**The outcome.** On 18 December 2026 the owner chose SQLite (decision 49). The recorder goes back to rc.12 and takes along what rc.13 taught us. That list is at the end, in [What we take back to SQLite](#what-we-take-back-to-sqlite). How the improved SQLite version measures is in [After decision 49](#after-decision-49-sqlite-improved).

**The versions.**

- **Before:** `v0.1.0-rc.12`. Recordings, people, devices and pairing codes are in SQLite (WAL, `synchronous=NORMAL`).
- **After:** `v0.1.0-rc.13`.
  - Recordings, people and devices are events in an embedded JetStream. Projections live in memory. The library stays in SQLite.
  - The same release also has the socket for commands, paired backups, `restore` and the event channel `GET /api/v1/events`.
  - `storage.sync` is `always` by default (an fsync per append). `2m` is the alternative.

**M** means measured. **J** means judged from reading the code.

The scripts and every raw result are in [`2026-12-17-nats-before-after/`](2026-12-17-nats-before-after/). [How to run them again](#how-to-run-it-again) is at the end.

## Summary

| | Better with rc.12 (SQLite) | Better with rc.13 (NATS) |
|---|---|---|
| Binary size | ✔ 15.9 against 28.0 MB | |
| Memory | ✔ about 15 MB less | |
| Dependencies | ✔ 31 against 47 modules | |
| Code size and test time | ✔ 2,700 fewer lines; 173 against 237 s | |
| Booking and cancel on the NAS, default settings | ✔ 27 against 59 ms; 23 against 116 ms | |
| Booking and cancel on the NAS with `2m` | | ✔ 7 and 6 ms (but the disks never sleep) |
| Bytes written per change on the Mac | | ✔ 4 to 54 times less |
| Bytes written per change on the NAS, default settings | ✔ 34 against 42 KB per booking | |
| Bytes read per booking | | ✔ 0.5 against 176 KB (from the page cache) |
| fsync per change | ✔ about 1 per 40 changes | 1 per change |
| Reading the list | | ✔ twice as fast on the NAS; on the Mac only with `always` |
| Writes during a recording | | ✔ 33 against 225 KB in 2 minutes (portable) |
| Idle: writes in 5 minutes | ✔ 0 bytes | 20 KB (Mac), 57 to 94 KB (NAS); `2m` syncs every 2 minutes |
| Idle: system calls in 5 minutes | ✔ about 90 | about 3,300 to 3,900 |
| Durability by default | | ✔ every change on disk before the answer |
| Restart on the NAS | ✔ 0.06 s | 0.11 to 1.85 s |
| Data folder on the Mac | | ✔ 1.1 against 4.9 MB (rc.12's WAL stays at its largest size) |
| Hops from request to disk | ✔ 5 | about 12 |
| Concepts to learn | ✔ tables and transactions | commands, events, projections, follower, "unsure", eras |
| Backup and restore | ✔ one file | two files that belong together, the socket, `restore` |
| Silent failures | ✔ fails loudly | a dead follower stays quiet; some bad events are skipped |
| State rules in one place | | ✔ (portable) |
| Live updates for the app | | ✔ (portable) |

**Judgement.** NATS buys an architecture more than features. Its measurable gains are less data written per change on an SSD, faster reads from memory, and an fsync per change by default. None of them matters at the size of one household. On the NAS, the per-change fsync makes it slower, and it wrote more there, too. Its costs show up everywhere: size, memory, the number of concepts, backup, and new failure modes that stay quiet. The visible gains of rc.13 don't need NATS: the event channel, fewer progress writes and the state rules in one place.

## Method

### Builds

Binaries from both tags, built as the Dockerfile builds them: `-trimpath -ldflags "-s -w"`, no cgo.

### Mac (M)

- An Apple-silicon Mac with an SSD. Both images ran in Docker (`frcmp:12`, `frcmp:13`), each on a fresh volume, with `/recordings` on a tmpfs.
- **The source.** A generated live stream: ffmpeg's `testsrc2` at 1280×720 and 25 fps, with a 440 Hz tone, as HLS with 2-second segments. A plain HTTP server served it, with a playlist of three channels.
- **The workload**, one step after another, in [`bench.py`](2026-12-17-nats-before-after/bench.py):
  1. add the playlist;
  2. 20 pairings;
  3. 500 bookings, 20 minutes apart (the server records at most two at a time);
  4. 100 reads of the list (`limit=200`);
  5. 250 cancels, each followed by a delete;
  6. a 2-minute live recording ("record now");
  7. 5 idle minutes;
  8. a restart.
- **Measured in the container:** bytes from `/proc/1/io` and memory from `/proc/1/status`, before and after each step.
- **Units.** KB and MB are decimal (1,000 and 1,000,000 bytes). Memory is Linux's kB divided by 1,000.
- **A second pass, under `strace -c`,** counted the system calls: fsync, write, pwrite, read, pread, openat and others. It ran from a sidecar container ([`strace.Dockerfile`](2026-12-17-nats-before-after/strace.Dockerfile)). strace slows everything down, so its latencies don't count. It skipped the recording.
- rc.13 ran with `always` and with `2m`. That makes three variants, each with and without strace: [`runall.sh`](2026-12-17-nats-before-after/runall.sh).

### NAS (M)

- A Synology NAS with a Celeron J3355 (2 cores) and 16 GB of memory. The data was on its disk volume, which uses btrfs.
- Both linux/amd64 binaries ran as a user process, without Docker, on 127.0.0.1: [`nas_bench.py`](2026-12-17-nats-before-after/nas_bench.py).
  - The host has no ffmpeg, so stand-in scripts printed a version and nothing else. So there was no recording on the NAS.
  - Bonjour was avoided: `exposure=internet`, with 127.0.0.1 as a trusted proxy.
- **The workload:** the playlist (from the Mac), 200 bookings, 50 list reads, 100 cancels and deletes, 5 idle minutes, a restart.
- rc.13 again ran with `always` and with `2m`.

### Code (J, partly M)

- Lines with `scc`-like counting. Cyclomatic complexity with `gocyclo`. Modules with `go list -m all` and `go list -deps`.
- `go test ./...` with the summed package times.
- A reviewer read both trees and traced one booking from request to disk. The main claims were checked again by hand: the follower, `Ping`, and the progress write.

### Not measured

- **CPU time.** Not recorded per step. The idle system calls below hint at it.
- **A recording on the NAS.** The host has no ffmpeg.
- **Power cuts.** Neither version's storage engine was tested by pulling power. rc.13's `TestPowerCut` only makes `Append` return an error.
- **Long-term growth.** The spike measured 100,000 events on the NAS: 1.07 s to replay, 61 MB after the replay and 85 MB at the peak ([`2026-12-17-nats-spike.md`](2026-12-17-nats-spike.md)).
- **The app's view.** The app follows the event channel and falls back to a list load every 30 seconds without it. Its behaviour wasn't compared.

## Results

### Size and dependencies (M)

| | rc.12 | rc.13 | Change |
|---|---:|---:|---|
| Binary, linux/amd64 | 15.9 MB (15,868,064 bytes) | 28.0 MB (28,037,280 bytes) | +12.2 MB (+77 %), nearly all of it the NATS server and its libraries |
| Binary, linux/arm64 | 14.9 MB | 26.0 MB | +11.1 MB |
| Binary, darwin/arm64 | 15.0 MB | 26.5 MB | +11.5 MB |
| Image (ffmpeg is most of it) | 521 MB | 536 MB | +3 % |
| Modules (`go list -m all`) | 31 | 47 | +16 |
| Packages in `go list -deps`, outside the standard library | 60 | 105 | +45 |
| Direct requirements | 4 | 6 | nats-server, nats.go |

The new modules: nats-server, nats.go, jwt, nkeys, nuid, klauspost/compress, highwayhash, go-tpm, the antithesis SDK, x/time, and test helpers. Most of them back NATS features the recorder doesn't use.

### Memory (RSS, M)

| | rc.12 | rc.13 `always` | rc.13 `2m` |
|---|---:|---:|---:|
| After start, empty, Mac | 21 MB | 36 MB | 38 MB |
| After 500 bookings, Mac | 27 MB | 41 MB | 44 MB |
| Peak during the recording, Mac | 27 MB | 46 MB | 50 MB |
| After the restart, with history, Mac | 23 MB | 36 MB | 38 MB |
| After start, empty, NAS | 15 MB | 29 MB | 30 MB |
| Peak after the work, NAS | 23 MB | 36 MB | 36 MB |

- About +15 MB, mostly the NATS server.
- In rc.13 the projections grow with the recordings kept. Each kept recording and its whole history is in memory. (Only `noted` entries stop at 500 per recording.) rc.12 reads them from disk when asked.

### Latency (median / p95, M)

| | rc.12 | rc.13 `always` | rc.13 `2m` |
|---|---:|---:|---:|
| Booking, Mac | 6.1 / 8.5 ms | 1.4 / 2.4 ms | 2.6 / 4.6 ms |
| Cancel, Mac (median) | 4.4 ms | 1.0 ms | 1.7 ms |
| List of 200, Mac | 3.3 / 4.9 ms | 1.8 / 3.2 ms | 3.6 / 6.8 ms |
| Pairing, Mac (median) | 0.6 ms | 1.0 ms | 0.9 ms |
| **Booking, NAS** | **26.5 / 50 ms** (max 552) | **59 / 75 ms** (max 646) | 7.1 / 12.6 ms (max 461) |
| **Cancel, NAS** | **23 / 63 ms** (max 1,735) | **116 / 499 ms** (max 1,137) | 5.8 / 10 ms (max 14) |
| List of 200, NAS | 26 / 37 ms | 12 / 18 ms | 13.5 / 20 ms |

- **On the NAS, `always` costs about 50 ms per fsync.** A booking makes one fsync. The cancel's time above is for the cancel alone, without the delete that followed it. On the Mac, a cancel and its delete made 4 fsyncs together, so a cancel probably makes 2.
- **rc.12 doesn't sync each commit.** With `synchronous=NORMAL`, only checkpoints sync, about one per 40 changes here. Its time goes into SQL and the CPU: 22,109 `pread` calls for 500 bookings (see below).
- **rc.12 is 4 to 5 times slower on the NAS than on the Mac** (booking 26.5 against 6.1 ms). Its CPU is a 2016 Celeron. rc.13 `always` is 40 to 100 times slower there, because of the fsyncs.

### Start and restart (M)

| | rc.12 | rc.13 `always` | rc.13 `2m` |
|---|---:|---:|---:|
| Restart, Mac: from `docker start` to ready | 0.36 s | 0.23 s | 0.26 s |
| Restart, Mac: from the token file to ready | 0.11 s | 0.11 s | 0.11 s |
| First start to ready, NAS | 2.6 s | 2.3 s | 3.3 s |
| Restart to ready, NAS | 0.06 s | 1.85 s | 0.11 s |

- On the Mac, the restart came after the whole run, with 250 bookings left and one recording.
- A first start creates the token, the database and, in rc.13, the stream. On the Mac it wasn't timed from the start of the container.
- rc.13 `always` took 1.85 s to restart on the NAS, in the one run that has its numbers. The cause wasn't looked into.

### Disk writes on the Mac (M)

Bytes that reached the block layer (`write_bytes`), and fsync calls from the strace pass.

| | rc.12 | rc.13 `always` | rc.13 `2m` |
|---|---:|---:|---:|
| Playlist | 102 KB | 111 KB | 106 KB |
| 20 pairings | 741 KB (37 KB each) | 180 KB, 40 fsync | 20 KB, 0 fsync |
| 500 bookings | 17.5 MB (35 KB each), 13 fsync | 2.4 MB (4.7 KB each), 500 fsync | 0.32 MB (0.6 KB each), 0 fsync |
| 250 cancels and deletes | 16.2 MB, 12 fsync | 4.4 MB, 1,000 fsync | 0.30 MB, 0 fsync |
| 2-minute recording, the recorder's own writes | 225 KB | 33 KB | 29 KB |
| 5 idle minutes after the work | 0, 0 fsync | 20 KB, 0 fsync | 20 KB, 3 fsync |
| Data folder after the run, before the restart | 4.9 MB (4.2 MB of it the WAL) | 1.1 MB | 1.1 MB |

- **rc.12 writes whole pages into the WAL**, about 9 pages of 4 KB per booking. But it syncs only at checkpoints.
- **rc.13 `always` writes little, but syncs every change.**
- **rc.13 `2m`** writes little and syncs every 2 minutes.
- **rc.12's WAL stays at its largest size** (4.2 MB here). A checkpoint reuses the file but doesn't shrink it. `journal_size_limit` would cap it.
- **The recording.** ffmpeg writes the video in both versions alike (not counted above: it is a separate process).
  - rc.12 looks at the recording's progress every 5 seconds and saves the row when a column changed. During capture the duration and the byte count change every time, so it saved every 5 seconds.
  - rc.13 keeps the duration and the byte count in memory until capture ends. It saves only when the tracks or what can be played changed (`internal/scheduler/job.go`).
  - That fix doesn't need NATS.

### Disk writes on the NAS (M)

| | rc.12 | rc.13 `always` | rc.13 `2m` |
|---|---:|---:|---:|
| 200 bookings | 6.9 MB (34 KB each) | **8.3 MB (42 KB each)** | 0.18 MB (0.9 KB each) |
| 100 cancels and deletes | 7.2 MB (72 KB each) | **15.5 MB (155 KB each)** | 0.14 MB (1.4 KB each) |
| 5 idle minutes after the work | 0 | 94 KB | 57 KB |
| Data folder after the run, after shutdown | 479 KB | 512 KB | 512 KB |

- **On the NAS, rc.13 `always` wrote more than rc.12, not less:** 1.2 times more per booking and 2 times more per cancel and delete.
- **A likely reason, not proven:** on btrfs, each fsync also writes file system metadata. The same booking wrote 4.7 KB on the Mac and 42 KB on the NAS. With `2m`, which syncs rarely, it wrote 0.9 KB. The scripts didn't count the NAS's fsyncs or separate the metadata.
- **So the Mac's gain doesn't carry over.** "4 to 54 times less" holds on the Mac (overlay on an SSD) and with `2m`. It doesn't hold on the NAS with the default.
- **Idle.** rc.12 wrote nothing in 5 minutes. rc.13 wrote 57 to 94 KB. The counters can't tell whether that was one flush or several, or whether the disks slept.

### Disk reads (M)

All reads came from the page cache (`read_bytes` was 0 everywhere). They still cost CPU and system calls.

| Mac | rc.12 | rc.13 |
|---|---:|---:|
| 500 bookings: bytes read / `pread` calls | 88 MB / 22,109 | 0.26 MB / 12 |
| 250 cancels and deletes: bytes read / `pread` calls | 184 MB / 45,682 | 0.14 MB / 5 |

- **rc.12 reads about 176 KB per booking and 740 KB per cancel and delete.** These are reads through the file system (`rchar`). None reached the disk.
- **A likely reason:** each change loads all open recordings (`findOpen`) to plan around them. With 500 booked, that is 500 rows each time, so the cost grows with the number of bookings. An index for open recordings exists already (migration 005). `statusSQL` isn't used here: only a list filtered by status uses it.
- rc.13 reads from memory, so it barely touches the file system.
- This is a cost of rc.12's queries, not of SQLite. Loading only the recordings near the new one's time would fix it. How much that saves needs measuring.

### System calls (M, strace pass on the Mac)

| | rc.12 | rc.13 `always` | rc.13 `2m` |
|---|---|---|---|
| 500 bookings | 22,109 pread, 8,284 pwrite, 1,609 write, 13 fsync | 12 pread, 500 pwrite, 1,027 write, 500 fsync | 11 pread, 500 pwrite, 1,033 write, 0 fsync |
| 250 cancels and deletes | 45,682 pread, 7,726 pwrite, 12 fsync | 5 pread, 1,000 pwrite, 1,000 fsync | 5 pread, 1,000 pwrite, 0 fsync |
| 20 pairings | 360 pwrite | 40 pwrite, 40 fsync | 40 pwrite |
| 5 idle minutes | 39 pread, 24 write, 26 read | 296 pread, 1,022 write, 1,685 read, 333 openat | 295 pread, 1,307 write, 1,969 read, 336 openat, 3 fsync |

- **Idle.** Of the calls traced, rc.12 made 89 in 5 minutes, rc.13 3,336 (`always`) and 3,910 (`2m`), with an `openat` about once a second. That is the embedded server's own housekeeping. It wakes the CPU. Only the traced kinds of call are counted (see `bench.py`).

### Durability (J, from the settings)

- **rc.12:** SQLite with WAL and `synchronous=NORMAL`. It is always consistent. A power cut can lose the changes since the last checkpoint.
- **rc.13 `always`:** every change is on disk before the answer.
- **rc.13 `2m`:** a power cut can lose the last 2 minutes.
- SQLite gets the same as `always` with `synchronous=FULL`. That costs one fsync per transaction, so about the same 50 ms on the NAS.
- **For this product, the owner's view (18 December 2026):** "It's only video recordings, not very important data. We aren't a bank." A few seconds of loss after a power cut is fine.

## Code

### Size (M)

| | rc.12 | rc.13 |
|---|---:|---:|
| Go lines, not tests | 16,179 | 18,903 (+2,724) |
| Go lines, tests | 14,090 | 15,776 (+1,686) |
| SQL migrations | 6 | 8 (007 and 008 only drop tables) |
| `go test ./...`, summed | 173 s | 237 s (scheduler 37 → 69 s, api 10 → 21 s) |

Lines per changed package, not tests:

| Package | rc.12 | rc.13 |
|---|---:|---:|
| scheduler | 2,452 | 3,304 |
| events (new) | – | 880 |
| app | 377 | 714 |
| control (new) | – | 231 |
| api | 1,518 | 1,716 |
| auth | 550 | 630 |
| backup | 160 | 243 |
| store | 407 | 375 |
| library | 1,419 | 1,447 |

Where the +2,700 lines went (J):

- **NATS itself:** about 880 lines (`events`).
- **Forced by a log inside the process:** about 600 lines (the socket, paired backups, `restore`).
- **Event-sourcing logic:** about 790 lines in the scheduler (`events.go` 475, `projection.go` 188, `unit.go` 127).
- **The event channel:** about 320 lines (`api/events.go` 180, `scheduler/feed.go` 140). It would work on SQLite with a change counter.

SQL statements: the scheduler went from 21 to 6 (it reads only the library now: channels, playlists and who has them), auth from 18 to 0.

### Complexity (M)

- **Functions over cyclomatic complexity 15:** 26 → 31. The average went down: 4.73 → 4.45.
- **New over 15:** `api.(*server).events` 22, `app.Restore` 17, `main.run` 16, `scheduler.follow` 16, `auth.(*Store).apply` 16.
- **Grown:** `Scheduler.Update` 32 → 36, `app.Serve` 27 → 33, `Scheduler.watch` 21 → 24.
- **Concurrency in the changed packages:** mutexes 3 → 11, uses of `chan` 17 → about 31. `go` statements barely changed (7 → 8), but the embedded server runs many goroutines of its own.

### One booking, from request to disk (J)

**rc.12: 5 hops, 1 store, 1 transaction.**
`api/recordings.go` → `booking.go Create` → `scheduler.go tx` → `booking.go book` → `recording.go insert` → commit.

**rc.13: about 12 hops, 2 stores and an embedded server.**
`api/recordings.go` → `booking.go` → `unit.go write` → `events/writer.go Do` (lock, "unsure") → a copy of the projection and a SQLite read of the channel → `booking.go book` → `unit.go emit` → `events.go take` → `events.Append` (expected last sequence, message id) → the JetStream file store → the follower goroutine (`follow.go`) → `projection.go apply` (and `auth.apply`) → `feed.note` → `Wait` → 201.

New ideas a contributor must learn in rc.13:

- a command against an event, and one commit per thing;
- unit, emit and take;
- the applier, stepper and shower interfaces;
- the writer lock, "unsure" and resync;
- the follower's position and the expected sequence;
- the projection, purges and the "gone" set;
- the eras of the event channel.

### Where the state machine lives (J)

- **rc.12:** the `steps` table and `advance` in `state.go`. Plus a second copy of the rules in SQL (`statusSQL`), and the library's own "playlist in use" query.
- **rc.13:** the `steps` table, 24 event types in `scheduler/events.go`, and the guard in `unit.go`. Replay trusts the log without checking the steps. The SQL copies are gone. **That is a real simplification, and it doesn't need NATS.**

### Simpler in rc.13 (J)

- The duplicated state rules in SQL are gone.
- Authentication reads memory, not SQL.

### Harder in rc.13 (J)

- **Backup** is no longer one file. A backup is a pair of files: the database and an event snapshot. With the server running, `backup` asks it through the socket. Without, it opens both stores itself. A `restore` command puts a pair back. Together about 600 lines.
- **`pair`** needs the running server. (`busy` and `backup` also work without it.)
- **Pairing codes** are lost at a restart.
- **No `sqlite3`** to look at the data. A debug listener was only proposed.
- **Two stores.** No write spans both, but some decisions do:
  - Deleting a playlist runs a SQLite transaction under the stream's writer lock. That part is fine.
  - A booking reads channels from SQLite under the writer lock, but a library refresh doesn't take that lock. rc.12 had one immediate transaction for all of it. The impact is low.
  - The backup pair is not one consistent cut: the event snapshot comes first, then the database, and not under the writer lock.
- **Event schemas** must stay readable forever.
- **Each nats-server update** is a data-format question. Backups use the archive format of server 2.15. The spec itself cites Jepsen's findings on 2.12.1.
- **A newer log refuses to start** in an older version. That is safe, but a downgrade then needs a restore.
- **Users had to pair again.** Recordings, people and devices weren't taken over. The admin's playlists stayed; other people's went with them (migration 008).

## Robustness

### Failures found in rc.13

1. **A dead follower goes unnoticed (M, in the code).**
   - When decoding or applying a commit fails, or the consumer errors, the follower stops for good (the goroutine in `Follow`, `internal/events/follow.go`).
   - From then on writes fail (first as "unsure", then with the follower's error), and reads are stale.
   - The health check `Log.Ping` asks whether the server runs, JetStream is on and the connection is up (`internal/events/events.go`). It doesn't ask about the follower. So `/readyz` stays green, and nothing restarts the recorder.
2. **One start on the NAS ended at once (M, not reproduced).**
   - It happened in the series rc.12 → rc.13 `always`, on the same port.
   - Its log was lost: the work folder was deleted before anyone read it.
   - Five more starts, alone and in the same order, all worked.
3. **Some damage is quiet (J).**
   - A bad event during the replay at start stops the start: that is loud.
   - A bad event while running stops the follower: see 1.
   - Events about a recording the projection doesn't know are skipped without a word.
   - JetStream's storage warnings only reach the log.
   - A corrupt SQLite file fails loudly.
4. **History is kept forever (J).**
   - Deleted recordings are purged. Nothing else expires, and nothing is compacted.
   - Devices write `seen` at most hourly, and those events stay. Revoked devices stay too.
   - For one household that is years away from mattering.
5. **A command can write several commits (J).** A crash between them is accepted: the next scheduler pass works the windows out again (decision 46c). rc.12 had one transaction instead.
6. **One lock for every command (J).** It includes the hourly `seen` write inside an authenticated request. rc.12 also serialised all writes (immediate transactions), so the reach is about the same. But rc.13 holds an fsync inside it.

### Shared by both

- Neither version tests its storage engine against a real power cut.

## What NATS brought, and what only came along

- **Needs the event log:**
  - The history is the truth, and projections read from memory.
  - Stream positions serve as the event channel's ids.
  - Later, an option for capture on other machines. Spec §14 says no milestone needs it.
  - (rc.12 already kept each recording's history in `recording_events`.)
- **Came in the same release, but works with SQLite too:**
  - the event channel, with a change counter as its id;
  - no progress write every 5 seconds;
  - the state rules in one place, without copies in SQL;
  - an fsync per change, if wanted (`synchronous=FULL`).

## What we take back to SQLite

From the numbers above, for the steps after decision 49:

1. **The event channel** (`GET /api/v1/events`, decision 48's contract). A change counter in SQLite gives the ids. The app already follows it, and falls back to a list load every 30 seconds without it.
2. **The state rules in one place.** One state machine in Go, a table of steps. No second copy in SQL.
3. **Fewer reads per change.** rc.12 read about 176 KB per booking, likely because each change loads all open recordings. Loading only those near the change should cut that.
4. **Fewer writes.**
   - The duration and byte count of a running recording stay in memory until capture ends. rc.12 saved them every 5 seconds.
   - Writes are batched for a few seconds instead of one transaction per change. That fits the owner's view: a few seconds of loss after a power cut is fine.
   - The WAL is capped (`journal_size_limit`), so the data folder stays small.
   - Nothing is written when nothing happens, so the disks can sleep.
5. **Health checks that see the parts that can die.** rc.13's follower problem goes with the follower. The lesson stays: `/readyz` must fail when a background loop has stopped.

## After decision 49: SQLite, improved

Measured on 18 December 2026, on the Mac only, with the same workload. "Improved" is `main` after the four steps of the [plan](../plans/2026-12-18-back-to-sqlite.md): the state machine, the event channel, and reading and writing less. rc.12 was measured again in the same session, to compare like with like. The NAS is still to do.

| | rc.12 | Improved | Target |
|---|---:|---:|---:|
| Bytes read per booking (page cache) | 160 KB | 2.2 KB | under 20 KB ✔ |
| Bytes read per cancel and delete | 714 KB | 3.2 KB | |
| Booking, median / p95 | 6.7 / 10.0 ms | 4.6 / 7.9 ms | |
| Bytes written per booking | 35 KB | 35 KB | under 20 KB ✘ |
| Recorder's own writes in a 2-minute recording | 225 KB | 123 KB | under 50 KB ✘ |
| 5 idle minutes | 0 | 0 | 0 ✔ |
| Data folder after the run | 4.8 MB | 1.0 MB | under 1.5 MB ✔ |
| Memory after a restart | 23.5 MB | 23.2 MB | |
| Booking on the NAS, median | 26.5 ms | not measured yet | under 15 ms |

**Where the reads went.** No read reached the disk in either version (`read_bytes` is 0); `rchar` counts what SQLite read again from the page cache. SQLite drops a connection's cache when another connection has written. rc.12's scheduler ran its transactions on whichever pooled connection was free, so each one read its pages afresh. Now its transactions have a connection of their own (`store.Writer`), and their pages stay in its cache.

**What didn't help.** Loading only the recordings near a booking brought reads down by nothing measurable while the cache was cold, and Codex showed it could miss a conflict down a chain of recordings. It was taken out.

**Why writes per booking stayed.** A booking is one commit that changes about nine pages: the recording's row, its indexes, its history entry and who wants it. WAL writes whole 4 KB pages, so that is 35 KB. Smaller pages would write less, but a database can only change its page size by being rebuilt, and a household books a few recordings a day: 35 KB each is nothing for a disk. The 2-minute recording halved, because the duration and size no longer go in every 5 seconds; the rest is its start, its tracks, its end and its files, each one commit.

The raw results are `results/mac-rc12-again.json` and `results/mac-sqlite-improved.json`.

## How to run it again

- **Mac.** Build `frcmp:12` and `frcmp:13` from the two tags with the repository's Dockerfile, and `frstrace` from `strace.Dockerfile`. Serve a playlist of three channels on port 8091 of the Mac's LAN address (`lab.py` does that with ffmpeg's test picture), then run `runall.sh`. It writes one JSON file per pass.
- **NAS.** Copy both linux/amd64 binaries and `nas_bench.py` to the NAS. Put stand-in `ffmpeg` and `ffprobe` scripts that print a version into `~/frbench/fakebin`. Then run, for each variant:

  ```sh
  python3 nas_bench.py BINARY WORKDIR PORT PLAYLIST_URL SYNC 200 300
  ```

- **The results** in [`results/`](2026-12-17-nats-before-after/results/):
  - `mac-rc12.json`, `mac-rc13-always.json`, `mac-rc13-2m.json`: the Mac passes;
  - `mac-*-strace.json`: the same under strace;
  - `nas-rc12.json`, `nas-rc13-always.json`, `nas-rc13-2m.json`: the NAS passes.
- **Fields.**
  - `write_bytes`, `read_bytes`, `wchar`, `rchar`, `syscw` and `syscr` come from `/proc/<pid>/io`, as differences over one step.
  - `mem_kb` comes from `/proc/<pid>/status`.
  - Latencies are in milliseconds, measured at the client.
