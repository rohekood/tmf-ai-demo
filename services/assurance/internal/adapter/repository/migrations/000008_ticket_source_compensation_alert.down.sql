-- LOSSY: the tickets opened from a compensation alert (source compensationAlert) are deleted, the older schema cannot hold them; rolling back past this version needs a backup first (MIGRATIONS.md s.4).
SET LOCAL lock_timeout = '5s';
DELETE FROM trouble_tickets WHERE source = 'compensationAlert';
ALTER TABLE trouble_tickets DROP CONSTRAINT trouble_tickets_source_check;
ALTER TABLE trouble_tickets ADD CONSTRAINT trouble_tickets_source_check
    CHECK (source IN ('serviceOrderFailed', 'orderHeld', 'manual'));
