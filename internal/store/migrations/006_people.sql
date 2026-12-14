-- Whose recordings and playlists these are (decision 34).
CREATE TABLE people (
    id         TEXT PRIMARY KEY,             -- UUIDv7; 'admin' is whoever has the admin token
    name       TEXT NOT NULL,
    created_at TEXT NOT NULL
) STRICT;
INSERT INTO people (id, name, created_at) VALUES ('admin', 'admin', strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));

-- Each client that was paired gets a person of its own. They are told apart
-- by name when they pair again, so a second one gets a part of its id.
INSERT INTO people (id, name, created_at) SELECT id, CASE
    WHEN lower(name) = 'admin' OR EXISTS (SELECT 1 FROM devices o WHERE lower(o.name) = lower(d.name) AND o.id < d.id)
    THEN name || ' ' || substr(id, -4) ELSE name END, created_at FROM devices d;
ALTER TABLE devices ADD COLUMN person_id TEXT REFERENCES people (id); -- always set
UPDATE devices SET person_id = id;

DELETE FROM pairing_codes;                   -- they last five minutes
ALTER TABLE pairing_codes ADD COLUMN person_id TEXT REFERENCES people (id); -- who made it; always set

-- Who has which playlist. The secrets are what this person last sent, so
-- that the same again changes nothing for the others.
CREATE TABLE playlist_people (
    playlist_id      TEXT NOT NULL REFERENCES playlists (id) ON DELETE CASCADE,
    person_id        TEXT NOT NULL REFERENCES people (id),
    name             TEXT NOT NULL,
    client_ref       TEXT,                   -- the client's own id: adding it again updates it
    url              TEXT NOT NULL,
    guide_url        TEXT,
    connection_limit INTEGER,
    PRIMARY KEY (playlist_id, person_id),
    UNIQUE (person_id, client_ref)
) STRICT;
INSERT INTO playlist_people (playlist_id, person_id, name, client_ref, url, guide_url, connection_limit)
    SELECT id, 'admin', name, client_ref, url, guide_url, connection_limit FROM playlists;
ALTER TABLE playlists DROP COLUMN name;
UPDATE playlists SET client_ref = NULL;      -- unused from now on; SQLite can't drop a UNIQUE column
CREATE INDEX playlists_url ON playlists (url);

CREATE TABLE recording_people (
    recording_id TEXT NOT NULL REFERENCES recordings (id) ON DELETE CASCADE,
    person_id    TEXT NOT NULL REFERENCES people (id),
    PRIMARY KEY (recording_id, person_id)
) STRICT, WITHOUT ROWID;
INSERT INTO recording_people (recording_id, person_id) SELECT id, 'admin' FROM recordings;

-- Two people's keys have nothing to do with each other. The old ones would
-- only have lasted a day.
DROP TABLE idempotency_keys;
CREATE TABLE idempotency_keys (
    person_id    TEXT NOT NULL REFERENCES people (id),
    key          TEXT NOT NULL,
    fingerprint  BLOB NOT NULL,              -- SHA-256 of the booking
    recording_id TEXT REFERENCES recordings (id) ON DELETE SET NULL,
    created_at   TEXT NOT NULL,
    PRIMARY KEY (person_id, key)
) STRICT, WITHOUT ROWID;
CREATE INDEX idempotency_keys_recording ON idempotency_keys (recording_id);
