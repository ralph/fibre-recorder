# Spike: an embedded NATS server as the event log

17 December 2026, step 0 of [`../specs/2026-12-17-event-sourcing.md`](../specs/2026-12-17-event-sourcing.md). The
program was thrown away, as a spike's is; this is what it measured.

## Setup

- nats-server 2.15.4 embedded (`DontListen`, `NoSigs`, JetStream, file storage), `nats.go` 1.56.0, Go 1.27.5, built for
  linux/amd64 without cgo (24 MB with `jsm.go` and `orbit.go` for the snapshot and batch tests).
- One stream as in the concept §4 (`DiscardNew`, `DenyDelete`, purges allowed), memory limit 64 MB, store limit 1 GB.
- Events of about 300 bytes of JSON, like a recording event: ids, times, a title, a few fields.
- Runs: a small NAS (Intel Celeron J3355, 2 cores, hard disks), once with the default sync (every 2 minutes) and once
  with `SyncAlways`; and a Mac (Apple silicon, SSD) for comparison.

## Results

| | NAS, sync 2 min | NAS, sync always | Mac, sync 2 min |
|---|---:|---:|---:|
| start, empty | 11 ms | 125 ms | 7 ms |
| append, expecting the stream's last sequence | 0.14 ms | 52 ms | 0.02 ms |
| atomic batch (1 to 10 messages, the same) | 800 ms | 1,270 ms | 36 ms |
| start with 100,000 events | 196 ms | – | 31 ms |
| replay 100,000 events into a projection (6,122 recordings) | 1.07 s | – | 0.10 s |
| memory: idle / after the replay (peak) | 19 MB / 61 MB (85 MB) | 19 MB | – |
| 100,000 events on disk | 30 MB | – | 30 MB |
| snapshot of them | 3.3 MB in 0.24 s | – | 3.2 MB in 0.04 s |
| restore | 1.8 s | – | 0.23 s |

The run with `SyncAlways` was stopped while filling the 100,000 events (each written to disk on its own); start,
replay and backup don't depend on the sync setting.

Checked as well, on both machines:

- An append expecting an older sequence is refused, as is a batch expecting one; nothing of the batch is written.
- Purging `fr.recording.<id>.>` removes exactly that recording's events (20 of 100,000).
- A snapshot (`jsm.go`, the archive format of server 2.15) restores to the same number of events.

## What follows

1. **Go.** Start, replay, memory and backup are small for a recorder: years of recordings fit in seconds and tens of
   megabytes.
2. **No atomic batches.** A batch costs a fixed 0.8 s on the NAS, whatever its size and the sync setting: for a single
   replica with file storage the server stages each batch in a file store of its own (`newBatchStore`,
   `SyncOnFlush`) and syncs it on commit. A booking that waits that long is noticeable. So the events of one command
   about one thing go into one message (concept §3); that needs neither `AllowAtomicPublish` nor `orbit.go`.
3. **Syncing every 2 minutes is the right default** (owner's decision, concept §9): `always` costs 52 ms per append
   on hard disks. That is still fine for a few events a minute, so it stays an option. (Later the same day `always`
   became the default after all: with an interval the server syncs a file on every tick, also when nothing was
   written, and that keeps hard disks awake; concept §9.)
4. **Memory:** the peak after the replay comes from fetching in batches of 1,000; the projection itself is small.
   The memory limit of the server can stay low (the stream is on disk).
