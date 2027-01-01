-- Transactional outbox (docs/architecture/POSTGRES_STANDARDS.md s.3): every change of a
-- promotion writes its campaign event here (evt.campaign.*, docs/interfaces/promotion.json) in the same transaction, and the relay publishes it.
-- The table is created with the scaffold so the schema is complete; the writer and the relay come with
-- the task promotion-campaign-event-producer (nothing writes to it before).
--
-- Deliberately NOT audited (no audit_trigger, unlike the three tables above): the rows are transient
-- relay bookkeeping whose every status change would otherwise double the audit volume, and the
-- state change an event reports is already audited on promotions.
CREATE TABLE outbox_events (
    id              UUID PRIMARY KEY,
    routing_key     VARCHAR(255) NOT NULL,
    payload         JSONB NOT NULL,
    -- Identity only (X-User-ID, X-Correlation-ID), never a credential.
    headers         JSONB,
    status          VARCHAR(50) NOT NULL DEFAULT 'PENDING'
                    CHECK (status IN ('PENDING', 'PUBLISHED', 'FAILED', 'DEAD')),
    created_at      TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT now(),
    processed_at    TIMESTAMP WITH TIME ZONE,
    -- Failed publish attempts; the event becomes DEAD (terminal) when the relay's cap is reached.
    attempts        INTEGER NOT NULL DEFAULT 0,
    -- When a FAILED event becomes due again; NULL means due immediately.
    next_attempt_at TIMESTAMP WITH TIME ZONE
);

-- The relay polls the undelivered rows oldest first; PUBLISHED history and DEAD rows stay out of
-- the index, so the poll stays cheap however large the history grows.
CREATE INDEX idx_outbox_events_undelivered ON outbox_events (created_at) WHERE status IN ('PENDING', 'FAILED');

-- The outbox pruner deletes PUBLISHED rows by age; partial, so the index holds only the rows
-- that are eligible and costs nothing for the PENDING ones.
CREATE INDEX idx_outbox_published ON outbox_events (created_at) WHERE status = 'PUBLISHED';
