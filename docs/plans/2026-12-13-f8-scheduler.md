# F8 Scheduler and recordings API implementation plan

**Status: done** ([#8](https://github.com/ralph/fibre-recorder/pull/8)). The merged code is the reference now; decision 29 says what the reviews changed.

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Book, change, stop and delete recordings through the API, and record them: in time, next to each other as far as the limits allow, following the guide, and across restarts. With this feature the server records for the first time.

**Architecture:** `internal/scheduler` owns the tables `recordings`, `recording_events` and `idempotency_keys`. Bookings change the database and wake up a loop. The loop's pass reads what is open, moves it with the guide, works out the windows (`plan`, a pure function) and starts what is due; each running recording is a job that has `recorder` capture it and `finalize` make its files. `internal/api` translates between JSON and the scheduler, `internal/app` wires it all up.

**Tech Stack:** Go 1.27, standard library and modernc SQLite; ffmpeg and ffprobe as programs.

**Spec:** [`../specs/2026-12-13-fibre-recorder-design.md`](../specs/2026-12-13-fibre-recorder-design.md) §4, §5, §6.1, §6.5, §6.6, §7. Decisions 20, 27, 28, 29. Roadmap row F8. The code was written together with this plan and is on `feature/f8-scheduler`; unlike the plans before it, this one doesn't repeat it.

## Global Constraints

- Nothing private in the repository (decision 0): playlists, guides and streams in tests are made up (`example.invalid`) or generated.
- Stream and playlist URLs never appear in logs, events or API answers (decision 3).
- Every wait goes through `internal/clock`; tests run on fake time in `testing/synctest` bubbles, with a real database.
- `api/openapi.yaml` is the contract: routes and problem codes are compared with it in a test.
- Standard `testing` only; `go test -race ./...` passes before every commit.

## Branch and pull request

- [ ] Before Task 1: `git checkout -b feature/f8-scheduler` from an up-to-date `main`.
- [ ] After the first commit: push, then open a **draft** pull request titled "F8: Scheduler and recordings API" whose body links this plan and ends with the Claude Code attribution line.
- [ ] After Task 5: follow the roadmap's workflow (`/simplify`, ready, `/code-review medium --fix`, Codex review, squash merge).

## Design notes (decision 29, on `main` with this plan)

- **One loop, no timers.** `Run` sleeps until something is due, 30 s at most. A pass that finds nothing to change only reads, so a NAS's disks can sleep.
- **`plan` is pure.** It gets the open recordings, the limit and the time, and sets each one's effective window. It's called for bookings on copies (is there room?) and by the loop (what now?). What runs comes first, then by start. A recording without a place keeps the window it wants and takes no room from others.
- **Waiting instead of failing.** If the guide moves recordings onto each other, the later one waits and starts as soon as it can.
- **A job is one goroutine** from the start of a capture to the last file. A job that ends without finishing (its files can't be deleted, say) isn't started again before the server is: `open` stays 1.
- **`update` doesn't give up.** What a capture came to is written again and again until the database takes it.

## File map

| File | Task | What |
|---|---|---|
| `internal/store/migrations/004_recordings.sql` | 1 | The three tables. |
| `internal/library/library.go`, `query.go` | 1 | `Delete` refuses while recordings need the playlist; `Showings`, `OnAir`, `ReloadPlaylist`, `FreshenGuide`. |
| `internal/scheduler/recording.go` | 1 | `Recording`, statuses, events; reading and writing them. |
| `internal/scheduler/plan.go` | 2 | Effective windows and who is in whose way. |
| `internal/scheduler/scheduler.go`, `guide.go`, `job.go` | 3 | The loop; following the guide; one recording from start to files. |
| `internal/finalize/finalize.go` | 3 | `Options.Reserve` is a function: the setting can be reloaded. |
| `internal/scheduler/booking.go` | 4 | `Create`, `Update`, `Cancel`, `Delete`, `Get`, `List`. |
| `internal/api/recordings.go`, `respond.go`, `library.go`, `info.go`, `api/openapi.yaml` | 5 | The API. |
| `internal/app/serve.go` | 5 | Wiring, and no start without ffmpeg. |

### Task 1: Tables, records, library

**Interfaces:**
- Produces: `scheduler.Recording`, `Status`, `Origin`, `Event`; `load`, `find`, `insert`, `save` (writes only what changed), `addEvent`; `library.InUseError{Recordings}`, `(*Library).Showings(ctx, channelID, title, from, to)`, `OnAir(ctx, channelID, at)`, `ReloadPlaylist(ctx, id)`, `FreshenGuide(ctx, id, age)`.

- [ ] `TestDeleteWithRecordings` (library): scheduled and running recordings keep a playlist, others outlive it.
- [ ] Commit.

### Task 2: The plan

**Interfaces:**
- Produces: `plan(recs, limit, now) (blocked map[string][]*Recording)`; `(*Recording).wants()`, `connects()`, `occupies()`, `closing(now)`.

- [ ] `TestPlan`: a table with one line per rule, each case planned twice (the result has to be stable).
- [ ] `FuzzPlan`: whatever is booked, there are never more at once than allowed, and nobody loses more than padding and the 30 s to connect.
- [ ] Commit.

### Task 3: The loop and the jobs

**Interfaces:**
- Consumes: `recorder.Recorder.Start`, `finalize.Finalizer.Run` and `Thumbnail`, `source.New`.
- Produces: `scheduler.New(Options) *Scheduler`, `Run(ctx)`.

Tests run against a real database and library with a fake capture and a fake finalizer:

- [ ] `TestProgramme`, `TestNow`, `TestConflict`, `TestOneConnection`, `TestWaits`, `TestNeverGetsAPlace`.
- [ ] `TestRestart`, `TestRestartWhileFinalizing`, `TestRestartAfterStop`, `TestMissingFolder`, `TestPendingFiles`, `TestStopAndCancel`.
- [ ] `TestFollowsTheGuide`, `TestFollowsWhileRecording`, `TestFreshensTheGuide`, `TestReloadsThePlaylist`.
- [ ] `TestQuiet`: a pass with nothing to do doesn't write.
- [ ] `TestRecordsForReal`: a playlist, a TS stream, the real ffmpeg, a restart in the middle, an MP4.
- [ ] Commit.

### Task 4: Bookings

**Interfaces:**
- Produces: `Create(ctx, Request, key) (*Recording, created bool, error)`, `Update(ctx, id, Change)`, `Cancel(ctx, id)`, `Delete(ctx, id)`, `Get(ctx, id) (*Recording, []Event, error)`, `List(ctx, Filter, after, limit)`; `ErrNotFound`, `ErrNoChannel`, `ErrNoProgramme`, `ErrInvalid`, `ErrState`, `ErrTooMany`, `ErrKeyReused`, `ConflictError{Recordings}`.

- [ ] `TestCreateRefuses`, `TestTooManyScheduled`, `TestIdempotency`, `TestLateBooking`, `TestUpdate`, `TestLongerAgainstOthers`, `TestDelete`, `TestList`.
- [ ] Commit.

### Task 5: API and wiring

**Interfaces:**
- Produces: `POST`, `GET /api/v1/recordings`; `GET`, `PATCH`, `DELETE /api/v1/recordings/{id}`; `POST /api/v1/recordings/{id}/cancel`; problem codes `conflict`, `invalid_state`, `idempotency_key_reused`, `playlist_in_use`, with the member `recordings`.

- [ ] `TestRecordingLifecycle`, `TestRecordingErrors`, `TestRoutesMatchOpenAPI`, `TestServeNeedsFFmpeg`.
- [ ] Commit.

## Left for later

- Playback, the thumbnail endpoint, `watch_while_recording` (F9). F9 also has to keep `RemoveRuns` away from recordings that somebody is watching live.
- Deleting old recordings automatically, series rules (M2).
