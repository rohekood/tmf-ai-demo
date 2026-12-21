-- Transactional outbox (docs/architecture/POSTGRES_STANDARDS.md s.3): events are
-- written in the same transaction as the state change and relayed by a worker.
CREATE TABLE IF NOT EXISTS outbox_events (
    id UUID PRIMARY KEY,
    routing_key VARCHAR(255) NOT NULL,
    payload JSONB NOT NULL,
    headers JSONB NOT NULL DEFAULT '{}'::jsonb,
    status VARCHAR(50) NOT NULL DEFAULT 'PENDING',
    created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    processed_at TIMESTAMP WITH TIME ZONE
);

CREATE INDEX IF NOT EXISTS idx_outbox_events_pending ON outbox_events (created_at) WHERE status = 'PENDING';

COMMENT ON COLUMN outbox_events.headers IS 'Propagation metadata only (correlation id, user); never the Authorization bearer token';
