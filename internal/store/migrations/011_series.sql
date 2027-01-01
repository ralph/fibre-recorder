-- Series rules (decision 58): which show to record on a channel, and what
-- became of its episodes.
CREATE TABLE series (
    id                 TEXT PRIMARY KEY,        -- UUIDv7; the older rule comes first
    title              TEXT NOT NULL,           -- as shown
    show               TEXT NOT NULL,           -- episode.Read's, or the beginning of a family
    family             INTEGER NOT NULL,
    channel_id         TEXT NOT NULL REFERENCES channels (id) ON DELETE CASCADE,
    at_minute          INTEGER,                 -- of the day; NULL: at any time
    days               INTEGER NOT NULL DEFAULT 0, -- bit 0 is Sunday; 0: every day
    zone               TEXT NOT NULL,           -- IANA name
    evening_minute     INTEGER,                 -- an evening show's usual time
    repeats            INTEGER NOT NULL,
    padding_before     INTEGER,                 -- seconds; NULL: the recorder's
    padding_after      INTEGER,
    created_at         TEXT NOT NULL,
    updated_at         TEXT NOT NULL
) STRICT;
CREATE INDEX series_channel ON series (channel_id);

CREATE TABLE series_people (
    series_id TEXT NOT NULL REFERENCES series (id) ON DELETE CASCADE,
    person_id TEXT NOT NULL REFERENCES people (id),
    PRIMARY KEY (series_id, person_id)
) STRICT, WITHOUT ROWID;

-- What was decided and has to be remembered longer than the guide and the
-- recording last.
CREATE TABLE series_episodes (
    id           INTEGER PRIMARY KEY,
    series_id    TEXT NOT NULL REFERENCES series (id) ON DELETE CASCADE,
    recording_id TEXT REFERENCES recordings (id) ON DELETE SET NULL,
    programme    TEXT NOT NULL,                 -- JSON, as in recordings
    guide_start  TEXT NOT NULL,                 -- where the guide last had it,
    title        TEXT NOT NULL,                 -- and how
    episode      TEXT NOT NULL,                 -- JSON: episode.ID
    version      INTEGER NOT NULL,              -- episode.Version; with another, it's read again from programme
    state        TEXT NOT NULL                  -- planned, had, missing, skipped
) STRICT;
CREATE INDEX series_episodes_series ON series_episodes (series_id, guide_start);
CREATE INDEX series_episodes_recording ON series_episodes (recording_id);
CREATE INDEX series_episodes_planned ON series_episodes (series_id, recording_id) WHERE state = 'planned';

-- What the guide showed in the last 30 days: a text on many of them is the
-- show's, not an episode's.
CREATE TABLE series_showings (
    series_id TEXT NOT NULL REFERENCES series (id) ON DELETE CASCADE,
    start     TEXT NOT NULL,
    end       TEXT NOT NULL,
    title     TEXT NOT NULL,
    episode   TEXT NOT NULL,                    -- JSON: episode.ID
    version   INTEGER NOT NULL,                 -- episode.Version; others are ignored
    PRIMARY KEY (series_id, start, title)
) STRICT, WITHOUT ROWID;

-- 0: this person wants it only because of a series. If nobody has booked a
-- recording by hand, it gives way to what people book.
ALTER TABLE recording_people ADD COLUMN by_hand INTEGER NOT NULL DEFAULT 1;
