-- What clients see of a recording's state and outcome (spec §5). The
-- scheduler keeps it with every change it makes, so a list filtered by
-- status reads it instead of working the rules out again in SQL
-- (decision 49). 007 and 008 were rc.13's.
ALTER TABLE recordings ADD COLUMN status TEXT NOT NULL DEFAULT '';
UPDATE recordings SET status = CASE state
    WHEN 'scheduled' THEN 'scheduled'
    WHEN 'waiting' THEN 'scheduled'
    WHEN 'recording' THEN 'recording'
    WHEN 'ending' THEN 'finalizing'
    WHEN 'joining' THEN 'finalizing'
    WHEN 'deleting' THEN 'deleting'
    ELSE outcome END;
