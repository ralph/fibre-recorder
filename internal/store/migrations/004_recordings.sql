-- Recordings, from the booking to the finished files (spec §4, §5).
CREATE TABLE recordings (
    id                 TEXT PRIMARY KEY,        -- UUIDv7
    origin             TEXT NOT NULL,           -- programme, manual, now
    title              TEXT NOT NULL,
    channel_id         TEXT REFERENCES channels (id) ON DELETE SET NULL, -- recordings outlive their playlist
    channel_name       TEXT NOT NULL,
    programme          TEXT,                    -- JSON: the guide's entry when it was booked; never changes
    follow_guide       INTEGER NOT NULL,
    guide_start        TEXT,                    -- where the guide last had the programme
    start_at           TEXT NOT NULL,           -- what is to be recorded, without padding
    end_at             TEXT NOT NULL,
    padding_before     INTEGER NOT NULL,        -- seconds
    padding_after      INTEGER NOT NULL,
    asked_at           TEXT NOT NULL,           -- the last time a client set the times: padding never starts before
    effective_start    TEXT NOT NULL,           -- with padding, less what neighbours need
    effective_end      TEXT NOT NULL,
    waiting            INTEGER NOT NULL DEFAULT 0, -- it was time to start, but others were in the way
    stopped_at         TEXT,                    -- by the user, while recording
    status             TEXT NOT NULL,
    outcome            TEXT NOT NULL DEFAULT '',   -- the status it gets once it's finalized
    reasons            TEXT NOT NULL DEFAULT '[]', -- JSON
    apple_playable     INTEGER NOT NULL DEFAULT 0,
    duration_ms        INTEGER NOT NULL DEFAULT 0,
    bytes              INTEGER NOT NULL DEFAULT 0,
    tracks             TEXT NOT NULL DEFAULT '[]', -- JSON
    parts              TEXT NOT NULL DEFAULT '[]', -- JSON; empty until it's finalized
    dir                TEXT NOT NULL DEFAULT '',   -- relative to the recordings folder
    open               INTEGER NOT NULL DEFAULT 1, -- the scheduler has something left to do
    started_at         TEXT,
    finished_at        TEXT,
    created_at         TEXT NOT NULL,
    updated_at         TEXT NOT NULL
) STRICT;
CREATE INDEX recordings_open ON recordings (id) WHERE open = 1;
CREATE INDEX recordings_channel ON recordings (channel_id);

CREATE TABLE recording_events (
    id           INTEGER PRIMARY KEY,
    recording_id TEXT NOT NULL REFERENCES recordings (id) ON DELETE CASCADE,
    at           TEXT NOT NULL,
    kind         TEXT NOT NULL,
    detail       TEXT                           -- JSON; no URLs
) STRICT;
CREATE INDEX recording_events_recording ON recording_events (recording_id, id);

-- So that a client can send a booking again without knowing whether the
-- first try arrived. Kept for a day.
CREATE TABLE idempotency_keys (
    key          TEXT PRIMARY KEY,
    fingerprint  BLOB NOT NULL,                 -- SHA-256 of the booking
    recording_id TEXT REFERENCES recordings (id) ON DELETE SET NULL,
    created_at   TEXT NOT NULL
) STRICT, WITHOUT ROWID;
CREATE INDEX idempotency_keys_recording ON idempotency_keys (recording_id);

-- The last try, whether it worked or not: what asks for a refresh out of turn
-- mustn't do so again and again.
ALTER TABLE playlists ADD COLUMN playlist_tried_at TEXT;
ALTER TABLE playlists ADD COLUMN guide_tried_at TEXT;
