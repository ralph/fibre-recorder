-- Paired clients. Only a hash of each token is stored (spec §8.1).
CREATE TABLE devices (
    id           TEXT PRIMARY KEY,           -- UUIDv7, so ids sort by creation
    name         TEXT NOT NULL,
    token_hash   BLOB NOT NULL UNIQUE,       -- SHA-256 of the token
    created_at   TEXT NOT NULL,
    last_seen_at TEXT,
    revoked_at   TEXT
) STRICT;

-- One-time pairing codes. In the database, not in memory, so that
-- `fibre-recorder pair` can make one without a network path to the server.
CREATE TABLE pairing_codes (
    id         INTEGER PRIMARY KEY,
    code_hash  BLOB NOT NULL,                -- SHA-256 of the six digits
    created_at TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    used_at    TEXT,
    failures   INTEGER NOT NULL DEFAULT 0    -- wrong tries while it was valid; five void it
) STRICT;
CREATE INDEX pairing_codes_active ON pairing_codes (expires_at) WHERE used_at IS NULL;
