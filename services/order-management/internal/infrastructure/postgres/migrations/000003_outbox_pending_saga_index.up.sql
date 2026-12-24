-- Serves the order-management duplicate-reply check (topic + payload->>'sagaId' among PENDING
-- rows). Partial, so it holds only the unpublished rows (a handful) however large the outbox of
-- PUBLISHED rows grows, and costs published rows nothing on insert-time maintenance.
CREATE INDEX idx_outbox_pending_saga ON outbox_events (topic, (payload->>'sagaId')) WHERE status = 'PENDING';
