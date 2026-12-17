# NATS JetStream: before and after (rc.12 against rc.13)

17 December 2026. The question: keep the event log on NATS JetStream (decisions 44 to 48), or go back to SQLite as the only store (rc.12)?

- **Before:** `v0.1.0-rc.12`. Recordings, people, devices and pairing codes are in SQLite (WAL, `synchronous=NORMAL`).
- **After:** `v0.1.0-rc.13`. Recordings, people and devices are events in an embedded JetStream; projections live in memory; the library stays in SQLite. The same release also has the socket for commands, paired backups, `restore` and the event channel `GET /api/v1/events`.

**M** means measured, **J** means judged from reading the code.

## Method

- Binaries built from both tags as the Dockerfile builds them (`-trimpath -ldflags "-s -w"`, no cgo).
- **Mac:** both images in Docker on an Apple-silicon Mac (SSD), a fresh volume each.
  - Workload: a playlist, 20 pairings, 500 bookings one after another, 100 list reads, 250 cancels and deletes, a 2-minute live recording of a generated HLS stream, 5 idle minutes, a restart.
  - Bytes from `/proc/1/io`, memory from `/proc/1/status`.
  - A second pass under `strace -c` counted the system calls: fsync, write, pwrite and so on.
- **NAS:** a Synology NAS with a Celeron J3355 and hard disks in RAID.
  - Both binaries ran as a user process on 127.0.0.1, with the data on the disks.
  - Workload: 200 bookings, 50 list reads, 100 cancels and deletes, 5 idle minutes, a restart.
  - No live recording there: the host has no ffmpeg.
- rc.13 was measured with `storage.sync = always` (the default) and with `2m`.

## Numbers

### Size and dependencies (M)

| | rc.12 | rc.13 | |
|---|---:|---:|---|
| Binary, linux/amd64 | 15.9 MB | 28.0 MB | +12.2 MB (+77 %), nearly all NATS server and its libraries |
| Binary, linux/arm64 | 14.9 MB | 26.0 MB | |
| Image (ffmpeg is most of it) | 521 MB | 536 MB | +3 % |
| Modules (`go list -m all`) | 31 | 47 | nats-server, nats.go, jwt, nkeys, nuid, klauspost/compress, highwayhash, go-tpm, … |
| Non-test / test Go lines | 16,179 / 14,090 | 18,903 / 15,776 | +2,724 / +1,686 |
| `go test ./...`, summed | 173 s | 237 s | scheduler 37 → 69 s, api 10 → 21 s |

### Memory (RSS, M)

| | rc.12 | rc.13 |
|---|---:|---:|
| After start, empty, Mac | 21 MB | 36 MB |
| With 500 bookings, Mac | 27 MB | 41–45 MB |
| During a recording, peak, Mac | 27 MB | 46–50 MB |
| After start, empty, NAS | 15 MB | 30 MB |

About +15 MB, mostly the NATS server. The projections grow with the recordings kept: each recording and its history is in memory. The spike measured 61 MB after replaying 100,000 events.

### Latency (median / p95, M)

| | rc.12 | rc.13 `always` | rc.13 `2m` |
|---|---:|---:|---:|
| Booking, Mac | 6.1 / 8.5 ms | 1.4 / 2.4 ms | 2.6 / 4.6 ms |
| Booking, **NAS** | 26.5 / 50 ms | **59 / 75 ms** | 7.1 / 12.6 ms |
| Cancel, **NAS** | 23 / 63 ms | **116 / 499 ms** (max 1.1 s) | 5.8 / 10 ms |
| List of 200, NAS | 26 / 37 ms | 12 / 18 ms | 13.5 / 20 ms |
| Restart to ready, 500 bookings, Mac | 0.11 s | 0.11 s | 0.11 s |
| Restart to ready, NAS | 0.06 s | 0.11 s | 0.11 s |

On the NAS's hard disks, `always` costs one fsync per change, about 50 ms. A cancel and delete makes two such changes (cancel, then the purge). rc.12 never waits for the disk: `synchronous=NORMAL` only syncs at checkpoints. Its time goes into SQL and into the CPU, with 22,000 `pread` calls for 500 bookings.

### Disk writes (M)

| | rc.12 | rc.13 `always` | rc.13 `2m` |
|---|---:|---:|---:|
| 500 bookings: bytes to disk | 17.5 MB (35 KB each) | 2.4 MB | 0.3 MB |
| 500 bookings: fsync | 13 (checkpoints) | 500 | 0 |
| 250 cancels and deletes: bytes / fsync | 16.2 MB / 12 | 4.4 MB / 1,000 | 0.3 MB / 0 |
| 2-minute recording, the recorder's own writes | 225 KB | 33 KB | 29 KB |
| 5 idle minutes after the work: bytes / fsync | 0 / 0 | 20 KB / 0 | 20 KB / 3 |
| 8 idle minutes, empty | – | one write (a state flush after start) | – |
| Data folder after the run | 4.8 MB (4 MB WAL) | 1.1 MB | 1.1 MB |

Read this as follows:

- rc.12 writes much more per change: whole pages into the WAL. But it syncs rarely.
- rc.13 `always` writes little, but syncs every change. On hard disks, the sync is what costs.
- **Disk sleep.** When nothing happens, neither rc.12 nor rc.13 `always` writes. rc.13 writes once, shortly after the last change. With `2m`, rc.13 syncs every 2 minutes, so the disks never sleep (decision 44f).
- **The recording itself.** ffmpeg writes the video in both versions alike. rc.12 also updated the recording's progress every 5 seconds. rc.13 stores progress only when something changed. That fix doesn't need NATS.

### Durability (J, from the settings)

- **rc.12:** SQLite with WAL and `synchronous=NORMAL`. It is always consistent, but a power cut can lose the last changes.
- **rc.13 `always`:** every change is on disk before the answer.
- SQLite would get the same with `synchronous=FULL`. That costs one fsync per transaction, so about the same 50 ms on hard disks.

## Code (J, with file references in the review notes)

- **One booking, from request to disk.**
  - rc.12: 5 hops through 1 store, in one SQL transaction.
  - rc.13: about 12 hops: the API, the scheduler, the unit, the writer lock, the projection, the append with the expected sequence, JetStream, the follower goroutine, the projection apply, the feed and the wait.
  - New ideas to learn: commands and events, a commit per thing, the projections, the follower, the "unsure" state, the eras of the event channel.
- **Complexity.** Functions over cyclomatic complexity 15 went from 26 to 31. Mutexes in the changed packages went from 3 to 11.
- **Two stores.** No write spans both. But some decisions read SQLite under the event writer's lock. A library refresh doesn't take that lock.
- **Simpler in rc.13.** The duplicated state rules in SQL (`statusSQL`, the library's "playlist in use") are gone. Authentication reads memory, not SQL.
- **Harder in rc.13.**
  - A backup is no longer a file copy. It needs the socket, the snapshot API, a pair of files and a `restore` command: about 600 lines.
  - `pair`, `busy` and `backup` need the running server.
  - Pairing codes are lost at a restart.
  - There is no `sqlite3` to look at the data.
  - Event schemas must stay readable forever.
  - Each nats-server update is a data-format question.
  - Users had to pair again (nothing was imported).

### Failure modes found (rc.13)

1. **A dead follower goes unnoticed (M, in the code).**
   - When decoding or applying a commit fails, or the consumer errors, the follower stops for good (`internal/events/follow.go`, the goroutine in `Follow`).
   - From then on, every write ends with "unsure" and reads are stale.
   - But the health check `Log.Ping` only asks whether the server runs (`internal/events/events.go:213`). So `/readyz` stays green and nothing restarts the recorder.
   - To fix if NATS stays: the health check must include the follower.
2. **One start on the NAS ended at once (M, not reproduced).**
   - It happened in the series rc.12 → rc.13 `always`, on the same port.
   - Its log was lost.
   - Five more starts, alone and in the same order, all worked.
3. **A corrupt log is quiet (J).**
   - JetStream's storage warnings only reach the log.
   - Events about a recording the projection doesn't know are skipped without a word.
   - A corrupt SQLite file fails loudly.
4. **The log never shrinks (J).**
   - Only deleted recordings are purged.
   - Devices write `seen` at most hourly, and those events stay.
   - For one household that is years away from mattering: the spike replayed 100,000 events in 1 s on the NAS.

## What NATS brought, and what only came along

- **Needs the event log:**
  - The history is the truth, and projections read from memory.
  - Stream positions serve as the event channel's ids.
  - Later, an option for capture on other machines. Spec §14 says no milestone needs it.
- **Came in the same release, but works with SQLite too:**
  - the event channel, with a change counter as its id;
  - no progress write every 5 seconds;
  - the state rules in one place;
  - a per-commit fsync, if wanted (`synchronous=FULL`).

## Verdict

| | Better with NATS | Better with SQLite |
|---|---|---|
| Binary, memory, modules, test time | | ✔ (−12 MB, −15 MB RSS, −16 modules) |
| Write volume per change | ✔ (5–50× less) | |
| fsyncs, latency on hard disks with `always` | | ✔ (26 against 59 ms booking, 23 against 116 ms cancel) |
| Latency with `2m` | ✔ | (but the disks never sleep) |
| Disk sleep | equal with `always` | equal |
| Durability by default | ✔ | (same with `synchronous=FULL`, at the same cost) |
| Reads (list) | ✔ (2×, from memory) | |
| Understandability, hops, concepts | | ✔ |
| Backup and restore | | ✔ (a file copy) |
| Robustness | | ✔ (one store, fails loudly; the follower issue above) |
| Live updates for the app | equal | equal, ported |

**Judgement.** NATS buys an architecture more than features. Its measurable gains are:

- less data written per change;
- faster reads from memory.

Neither matters at the size of one household. Its costs show up in every area: size, memory, the number of concepts, backup, and new silent failure modes. The visible gains of rc.13 can be ported back onto SQLite: the event channel, fewer progress writes, and the state rules in one place.
