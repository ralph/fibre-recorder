-- Playlists the clients pushed (decision 2). url and guide_url are secrets:
-- never returned in full, never logged (spec §4).
CREATE TABLE playlists (
    id                   TEXT PRIMARY KEY,      -- UUIDv7
    name                 TEXT NOT NULL,
    client_ref           TEXT UNIQUE,           -- the client's own id: adding it again updates it
    url                  TEXT NOT NULL,
    guide_url            TEXT,                  -- set by the client
    m3u_guide_url        TEXT,                  -- url-tvg from the playlist, used when guide_url is empty
    connection_limit     INTEGER,               -- streams the subscription allows at once; NULL: no limit
    created_at           TEXT NOT NULL,
    updated_at           TEXT NOT NULL,
    playlist_refreshed_at TEXT,
    playlist_next_at     TEXT NOT NULL,
    playlist_error       TEXT,
    playlist_failures    INTEGER NOT NULL DEFAULT 0,
    playlist_generation  INTEGER NOT NULL DEFAULT 0, -- bumped by every request that makes it due
    guide_refreshed_at   TEXT,
    guide_next_at        TEXT NOT NULL,
    guide_error          TEXT,
    guide_failures       INTEGER NOT NULL DEFAULT 0,
    guide_generation     INTEGER NOT NULL DEFAULT 0
) STRICT;

-- Channels keep their id across refreshes (matched by tvg-id, then name,
-- then URL); one missing from a refresh gets gone_at and stays.
CREATE TABLE channels (
    id          TEXT PRIMARY KEY,               -- UUIDv7
    playlist_id TEXT NOT NULL REFERENCES playlists (id) ON DELETE CASCADE,
    position    INTEGER NOT NULL,               -- order in the playlist
    name        TEXT NOT NULL,
    number      TEXT,
    group_title TEXT,
    logo        TEXT,
    tvg_id      TEXT,
    tvg_name    TEXT,
    stream_url  TEXT NOT NULL,                  -- a secret, like the playlist's URL
    user_agent  TEXT,
    referrer    TEXT,
    created_at  TEXT NOT NULL,
    updated_at  TEXT NOT NULL,
    gone_at     TEXT
) STRICT;
CREATE INDEX channels_playlist ON channels (playlist_id, id);            -- /channels?playlist= pages by id
CREATE INDEX channels_listed ON channels (playlist_id) WHERE gone_at IS NULL; -- the channel count per playlist

-- Guide entries. XMLTV has no programme id: identity is (channel, start, title).
CREATE TABLE programmes (
    channel_id  TEXT NOT NULL REFERENCES channels (id) ON DELETE CASCADE,
    start       TEXT NOT NULL,
    end         TEXT NOT NULL,
    title       TEXT NOT NULL,
    subtitle    TEXT,
    description TEXT,
    episode     TEXT,
    category    TEXT,
    image       TEXT,
    PRIMARY KEY (channel_id, start, title)
) STRICT, WITHOUT ROWID;
CREATE INDEX programmes_time ON programmes (start, channel_id); -- the whole guide for a time range; pruning

-- A guide refresh parses into this table in small transactions, then swaps
-- it into programmes in one short one, so a large guide never holds the
-- write lock for the whole download. Refreshes run one at a time.
CREATE TABLE guide_staging (
    channel_id  TEXT NOT NULL,
    start       TEXT NOT NULL,
    end         TEXT NOT NULL,                  -- '' until filled from the next programme
    title       TEXT NOT NULL,
    subtitle    TEXT,
    description TEXT,
    episode     TEXT,
    category    TEXT,
    image       TEXT,
    PRIMARY KEY (channel_id, start, title)
) STRICT, WITHOUT ROWID;
