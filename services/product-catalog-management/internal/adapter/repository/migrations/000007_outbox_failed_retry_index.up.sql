-- The retry poll selects FAILED rows whose next_attempt_at has passed. The existing status index
-- cannot serve that range predicate; this partial index covers only the (small) FAILED set, so
-- the poll stays cheap however large the PUBLISHED history grows.
CREATE INDEX idx_outbox_events_failed_next_attempt
  ON outbox_events (next_attempt_at)
  WHERE status = 'FAILED';
