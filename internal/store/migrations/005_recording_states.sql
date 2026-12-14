-- One state says where a recording is in its life (spec §5). Before, that
-- was spread over status, open, waiting, stopped_at and parts.
UPDATE recordings SET stopped_at = NULL WHERE status IN ('recording', 'finalizing') AND stopped_at >= effective_end; -- it was over anyway
ALTER TABLE recordings ADD COLUMN state TEXT NOT NULL DEFAULT ''; -- see internal/scheduler/state.go
UPDATE recordings SET state = CASE
    WHEN status = 'scheduled' AND waiting = 1 THEN 'waiting'
    WHEN status = 'scheduled' THEN 'scheduled'
    WHEN status = 'recording' AND stopped_at IS NULL THEN 'recording'
    WHEN status = 'recording' THEN 'ending'
    WHEN status = 'finalizing' THEN 'joining'
    WHEN open = 0 THEN 'done'
    WHEN parts = '[]' THEN 'pending'
    ELSE 'tidying' END;
-- outcome is what becomes of it: completed, partial, failed or cancelled; ''
-- until that's known.
UPDATE recordings SET outcome = status WHERE status IN ('completed', 'partial', 'failed', 'cancelled');
DROP INDEX recordings_open;
ALTER TABLE recordings DROP COLUMN open;
ALTER TABLE recordings DROP COLUMN status;
ALTER TABLE recordings RENAME COLUMN waiting TO waited; -- others were in the way when it was time to start
ALTER TABLE recordings ADD COLUMN pending_reason TEXT NOT NULL DEFAULT ''; -- why the files can't be made yet
UPDATE recordings SET pending_reason = coalesce((SELECT json_extract(detail, '$.reason') FROM recording_events
    WHERE recording_id = recordings.id AND kind = 'mp4_pending' ORDER BY id DESC LIMIT 1), '') WHERE state = 'pending';
CREATE INDEX recordings_open ON recordings (id) WHERE state <> 'done';
