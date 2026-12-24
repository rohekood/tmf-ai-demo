-- The outbox pruner deletes PUBLISHED rows by age; partial, so the index holds only the rows
-- that are eligible and costs nothing for the PENDING ones.
CREATE INDEX idx_outbox_published ON outbox_events (created_at) WHERE status = 'PUBLISHED';
