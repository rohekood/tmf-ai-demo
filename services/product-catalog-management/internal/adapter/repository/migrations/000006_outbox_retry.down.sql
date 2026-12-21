-- DEAD is unknown to the previous schema's worker; fold it back into FAILED.
UPDATE outbox_events SET status = 'FAILED' WHERE status = 'DEAD';
ALTER TABLE outbox_events
  DROP COLUMN next_attempt_at,
  DROP COLUMN attempts;
