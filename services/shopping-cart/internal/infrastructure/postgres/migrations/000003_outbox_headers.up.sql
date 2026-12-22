-- Identity and correlation of the request that produced the event, as a JSON object with only the
-- keys user, X-User-ID and X-Correlation-ID (docs/design/01_architecture_eda.md s.4.2, GAP-012).
-- Never the caller's Authorization bearer token: a row sits at rest in the database. NULL for rows
-- written before this migration and for requests without a user or correlation id.
ALTER TABLE outbox_events ADD COLUMN IF NOT EXISTS headers JSONB;
