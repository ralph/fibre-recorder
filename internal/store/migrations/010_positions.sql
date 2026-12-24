-- How far each person has watched a recording (decision 55). No row: from
-- the start.
CREATE TABLE recording_positions (
    recording_id TEXT NOT NULL REFERENCES recordings (id) ON DELETE CASCADE,
    person_id    TEXT NOT NULL REFERENCES people (id),
    position_ms  INTEGER NOT NULL,
    PRIMARY KEY (recording_id, person_id)
) STRICT;
