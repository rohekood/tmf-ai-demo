-- TMF623 SLA clock: the due date of a ticket (TMF621 expectedResolutionDate) from the rule table at
-- the time it was opened, and when the monitor marked it breached. Tickets that predate the clock
-- have no due date and never breach. The audit trigger covers the new columns (row_to_json).
ALTER TABLE trouble_tickets
    ADD COLUMN expected_resolution_date timestamptz,
    ADD COLUMN sla_breached_at          timestamptz;
-- What the monitor scans: open, unmarked tickets by due date.
CREATE INDEX trouble_tickets_sla_due_idx ON trouble_tickets (expected_resolution_date)
    WHERE sla_breached_at IS NULL AND status IN ('acknowledged', 'inProgress');
