SET LOCAL lock_timeout = '5s';
-- gap-025-compensation-alert-assurance-consumer: a ticket can now come from the jeopardy alert of a
-- compensating deactivation that failed (evt.service.order.jeopardy.alert.created), source
-- 'compensationAlert'. Widening a CHECK is safe for the previous release, which never writes it.
ALTER TABLE trouble_tickets DROP CONSTRAINT trouble_tickets_source_check;
ALTER TABLE trouble_tickets ADD CONSTRAINT trouble_tickets_source_check
    CHECK (source IN ('serviceOrderFailed', 'orderHeld', 'manual', 'compensationAlert'));
