# Back to SQLite, with what rc.13 taught

18 December 2026. Decision 49. The comparison behind it: [`../research/2026-12-17-nats-before-after.md`](../research/2026-12-17-nats-before-after.md).

**Goal.** The recorder runs on one SQLite database again, as in rc.12. It keeps the event channel, gets one state machine for recordings, and reads and writes less.

**How.** Four pull requests, one after another. Each one is tested, reviewed and merged before the next starts. A release (rc.14) comes after the last one, when the owner says go.

## Step 1: back to rc.12

**What.**

- The code goes back to `v0.1.0-rc.12`: `internal/`, `cmd/`, `go.mod`, `go.sum`, `packaging/`, `api/openapi.yaml`, and the guides in `docs/guide/` that rc.13 changed.
- This is one commit that restores those paths from the tag, not five reverts. Nothing between rc.12 and rc.13 touched them for any other reason.
- Gone again: the embedded NATS server, the socket, the paired backups, `restore`, `storage.sync`, and the event channel (it comes back in step 3).
- Back again: backups as a file copy; `pair`, `busy` and `backup` without the running server; pairing codes that survive a restart.
- **The docs stay.** Decisions 44 to 48 stay in the log as history. The event-sourcing concept gets a line at the top: replaced by decision 49. The design spec loses what rc.13 added to it.

**A data folder from rc.13.**

- rc.13's database has migrations 007 and 008, which dropped the tables for recordings, people and devices. rc.12's code refuses it: "database schema version 7 is newer than this fibre-recorder knows".
- **What the server does instead.** At start, before it opens the database, it looks for rc.13's traces: migration 007 or 008 in the database, or an `events` folder.
  - It moves `fibre-recorder.db`, its `-wal` and `-shm` files, the `events` folder and the socket into `<data>/rc13-<time>/`.
  - It logs one warning that says what it moved and why.
  - It starts with a new, empty database. The admin token file stays, so the admin keeps access. Everybody else pairs again.
  - The recordings' files stay where they are. They aren't deleted.
- **Why not take the data over.** rc.13 was a pre-release for about a day. It kept people and recordings only in its event log. Reading that log needs NATS, which this step removes. Taking rc.13's data over would cost more than it gives.
- **Migrations from now on start at 009.** 007 and 008 mean rc.13, forever.

**Tests.**

- The tests of rc.12 pass again.
- New: a data folder with an rc.13 database and an `events` folder starts, moves both aside, and serves an empty recorder with the old admin token.

**Done when** CI is green, the image starts on a fresh folder and on an rc.13 folder, and the app works against it with the 30-second list load (no event channel yet).

## Step 2: one state machine for recordings

rc.12 already has the table of steps (`steps` in `internal/scheduler/state.go`) and `advance`. But the rules are spread out:

- **Each caller writes what a step means.** Taking the step, adding the history entry and saving the row are three calls in each place. `booking.go`, `job.go` and `scheduler.go` each do it their own way.
- **A copy of the rules in SQL.** `statusSQL` says in SQL what `lapse` and `Status` say in Go. The list filter by status uses it.
- **A second copy in the library.** The library's "playlist in use" query (`library.go`) repeats `claims` and `lapse` in SQL.

**What.**

- **One place that changes a recording.** A function takes a recording, a step, the time and what happened. In one transaction it:
  1. checks the step against `steps`;
  2. sets the new state (and the outcome, for steps that conclude);
  3. adds the history entry to `recording_events`;
  4. saves the row.
  Nothing else writes `state` or `outcome`. A test checks that no other code in the package does.
- **The status is stored.** The row gets a `status` column, which that function keeps up to date. The list filters on it with an index, without `statusSQL`.
- **`lapse` stays a reading rule.** A recording whose time is over shows `finalizing` at once, even before the scheduler has taken the step. The list's query asks for `recording` rows whose end has passed as `finalizing`: one small, named rule, next to the Go one, with a test that compares both.
- **The library asks the scheduler.** Deleting a playlist asks the scheduler whether a recording claims it, as rc.13 did (`busy.go`). The SQL copy goes.
- **The spec's table of states** stays the reference. The existing test that compares it with `steps` stays.

**Tests.** Every step from every state: allowed or `ErrState`, the state and status afterwards, and the history entry. The list's status filter for each status, including a recording whose time has just passed.

**As built (PR 3).**

- The function is `take` (`state.go`). The `steps` table also names each step's history entry and the outcome it gives, so callers pass only what varies: the capture's outcome, and the entry's detail.
- `TestOnlyTake` reads the package's code and fails if anything but `take` sets `State`, `Outcome` or `FinishedAt` (and `lapse`, which only sets `State` in memory).
- Migration 009 adds `status` and fills it from `state` and `outcome`; a test runs its fill against `Status`. No index on it, so a state change writes no extra index: a filter for open statuses keeps using the index of open recordings (`state <> 'done'`), and one for finished ones reads the history anyway.
- The reasons go into `move` with the outcome, so `take` sets them too; `fail` and `Delete` no longer repeat its check.
- **Changed from the plan:** the library doesn't ask the scheduler. The scheduler imports the library, so the library can't call it without a hook in its constructor and a fake in its tests. Instead its query now reads the stored `status` (`scheduled`, or `recording` while its time is on). That is the same rule as `listedStatus`, and `TestPlaylistInUse` holds it to `claims` through the real library.

## Step 3: the event channel on SQLite

The contract is decision 48's, unchanged. The app already follows it.

**What.**

- **A change counter.** Each change to a recording that a client can see raises one counter, kept in `meta`, in the same transaction as the change. The recording row keeps the counter value of its last change.
- **The feed.** In memory, the last 1,024 changes: counter value, recording id, removed or not. The function from step 2, and the delete, add to it after their transaction commits.
- **`GET /api/v1/events`** as in rc.13:
  - It starts with `reset`.
  - `recording` carries what `GET /api/v1/recordings/{id}` shows this caller; `recording_removed` carries `{"id"}`.
  - The event id is the counter value.
  - A client that comes back with `Last-Event-ID` gets what it missed, or a `reset` if the feed no longer reaches back that far.
  - The era is the server id plus the start time, so a restart means `reset`.
  - Separate mode: each person sees only their own recordings and shared ones.
- **`capabilities.events: true`** in `/info`.
- From rc.13 come the handler (`api/events.go`), the feed (`scheduler/feed.go`) and their tests, adapted to the counter.

**Tests.** rc.13's tests for the channel, plus: a change and its event agree on the counter; a restart sends `reset`; a client that is too far behind gets `reset`.

**As built (PR 4).**

- **Changed from the plan: the counter is only in memory.** A restart is a new era, so every client loads the list again; a counter in `meta` and on each row would be writes for nothing. The feed counts changes, as rc.13 counted commits.
- **How changes reach the feed.** `Scheduler.tx` keeps, per transaction, the recordings it changed and whose they are (`touch`, called from `insert`, `save`, `want`, `leave` and the final delete). After the commit, each goes into the feed once. A rolled-back transaction tells nobody.
- **A capture's progress alone is no event**, as decision 48 says: a `save` that changes only the duration and the byte count doesn't touch.
- `auth.Store.Active` is a query now (rc.13 kept devices in memory).
- **A change of phase** (connecting, recording, interrupted) is an event, too. It isn't stored, so the capture's watch loop touches the recording when the phase it last told changes.
- The history of a recording is not part of an event (the list's shape has no history), so `addEvent` doesn't touch.
- Booking a programme one has booked already changes nothing and tells nobody. A reload that changes `separate` starts a new era at once (`Scheduler.Reconfigured`).
- The handler waits for its write-deadline callback before it returns (HTTP/2 must not see the writer afterwards), and a server stop ends a write that hangs.
- Two commits may reach the feed in the other order. That does no harm: an event carries the recording as it is when it's sent.
- From rc.13: `api/events.go`, `scheduler/feed.go` and their tests, nearly unchanged.

## Step 4: read less, write less

The owner's view: "It's only video recordings. We aren't a bank." Losing the last few seconds after a power cut is fine.

**What already holds.** SQLite in WAL mode with `synchronous=NORMAL` doesn't sync each change. The kernel writes the WAL to disk every few seconds, and SQLite syncs at checkpoints. That is the owner's "every few seconds" already. This step makes each change smaller and stops the needless ones.

**What.**

- **Read only what a change needs.** rc.12 read about 176 KB per booking and 740 KB per cancel and delete. The likely reason: each change loads all open recordings (`findOpen`) to plan around them, so the cost grows with the number of bookings. Load only the recordings whose time is near the change's, and check the queries with `EXPLAIN QUERY PLAN`.
- **Progress stays in memory.** rc.12 saves a running recording when a column changed, and its duration and byte count change every 5 seconds. Keep those two in memory until capture ends, as rc.13 does, and save only when the tracks or what can be played changed. The history entries from capture still go in at once.
- **`last_seen_at` in memory.** A device's last-seen time is kept in memory and written at most every few minutes, all devices in one transaction, and at shutdown. A request no longer writes.
- **The WAL stays small.** `journal_size_limit` caps it after a checkpoint, so the data folder doesn't keep 4 MB of old WAL.
- **Nothing when nothing happens.** No timer writes to the database while no recording runs and nobody calls. Checked by an idle run of 5 minutes: 0 bytes written.
- **Batching more** (several commands in one transaction) only if the numbers after the points above still call for it. It would make answers wait for the batch.

**Targets**, measured with the scripts from the comparison, on the Mac and on the NAS:

| | rc.12 | Target |
|---|---:|---:|
| Bytes read per booking | 176 KB | under 20 KB |
| Bytes written per booking (Mac) | 35 KB | under 20 KB |
| Booking on the NAS, median | 26.5 ms | under 15 ms |
| Recorder's own writes in a 2-minute recording | 225 KB | under 50 KB |
| 5 idle minutes | 0 | 0 |
| Data folder after the run | 4.8 MB | under 1.5 MB |

The results go into the comparison doc as a third column.

**As built (PR 5).** Measured on the Mac; the numbers are in the [comparison](../research/2026-12-17-nats-before-after.md#after-decision-49-sqlite-improved).

- **The scheduler has a write connection of its own** (`store.Writer`). SQLite drops a connection's page cache when another one writes; on its own connection the scheduler finds its pages again. Reads per booking: 160 KB → 2.2 KB. That was the cause, not `findOpen` as such.
- **Changed from the plan: no "only what's near".** Planning a booking with nearby recordings only could miss a conflict down a chain, a programme the guide had moved, and wrote wrong windows (Codex). With a warm cache, loading all open recordings costs little, so it went.
- **Progress stays in memory** as planned; a recording that is ending shows its capture's values, too. A watch tick with nothing new opens no transaction.
- **`last_seen_at` stays as it was:** written at most once an hour per device, on a request. No timer, so idle stays at 0 bytes; a flush on shutdown would add more than it saves.
- **`journal_size_limit`** is 256 KB: the data folder after the run is 1.0 MB instead of 4.8.
- **Two targets aren't met.** A booking still writes 35 KB: one commit of about nine 4 KB pages. A 2-minute recording writes 123 KB (was 225). Both are a few commits a day for a household; smaller pages would need every database rebuilt. Batching isn't worth it either.
- **One known cost of the single connection:** the scheduler's writes now wait one after the other. If another connection held the write lock for the whole shutdown, the final writes of many captures could add up their 5-second waits. The library's and the devices' transactions take milliseconds, so this stays theoretical (Codex).
- The NAS numbers come with the next NAS test.

## After the steps

- The test plan in the app's repository gets the steps for rc.14: an update from rc.12 keeps everything; live updates work again.
- **The release.** rc.14, when the owner says go. The release notes say: from rc.12, everything stays; from rc.13, the data is moved aside and people pair again.
