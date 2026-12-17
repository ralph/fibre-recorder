-- The recordings, their events and their people are on the event stream now
-- (decision 46). It starts fresh: nothing is taken over (decision 44, the
-- concept's §11). The idempotency keys go with the bookings' events.
DROP TABLE idempotency_keys;
DROP TABLE recording_people;
DROP TABLE recording_events;
DROP TABLE recordings;
