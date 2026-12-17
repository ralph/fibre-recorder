-- People and their devices are on the event stream now, and pairing codes
-- live in the server's memory (decision 47). It starts fresh: pair again.
DROP TABLE pairing_codes;
DROP TABLE devices;

-- Who has which playlist stays here, with the library, but the people it
-- names are on the stream: the reference to people goes.
CREATE TABLE playlist_people_new (
    playlist_id      TEXT NOT NULL REFERENCES playlists (id) ON DELETE CASCADE,
    person_id        TEXT NOT NULL,
    name             TEXT NOT NULL,
    client_ref       TEXT,                   -- the client's own id: adding it again updates it
    url              TEXT NOT NULL,
    guide_url        TEXT,
    connection_limit INTEGER,
    PRIMARY KEY (playlist_id, person_id),
    UNIQUE (person_id, client_ref)
) STRICT;
-- Only the admin is somebody from the start: other people's playlists go
-- with them, and so does a playlist that nobody has then.
INSERT INTO playlist_people_new SELECT playlist_id, person_id, name, client_ref, url, guide_url, connection_limit
    FROM playlist_people WHERE person_id = 'admin';
DROP TABLE playlist_people;
ALTER TABLE playlist_people_new RENAME TO playlist_people;

DELETE FROM playlists WHERE id NOT IN (SELECT playlist_id FROM playlist_people);

DROP TABLE people;
