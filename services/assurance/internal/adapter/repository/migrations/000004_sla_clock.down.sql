DROP INDEX IF EXISTS trouble_tickets_sla_due_idx;
ALTER TABLE trouble_tickets
    DROP COLUMN IF EXISTS sla_breached_at,
    DROP COLUMN IF EXISTS expected_resolution_date;
