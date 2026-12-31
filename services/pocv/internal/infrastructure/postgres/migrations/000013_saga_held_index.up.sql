-- The saga monitor now looks at HELD sagas (credit referral review SLA: a reminder, then an
-- automatic rejection): it pages through them by id. HELD sagas are few and the partial index
-- holds only them, so the scan stays an index scan whatever the table's size and costs nothing
-- for the other statuses. Additive and idempotent; old code ignores the index.
-- Note: CREATE INDEX (not CONCURRENTLY, which cannot run in golang-migrate's multi-statement
-- transaction) holds a write lock on saga_instances while it builds; acceptable at the current
-- table size, as for 000009.
CREATE INDEX IF NOT EXISTS idx_saga_instances_held ON saga_instances (id) WHERE status = 'HELD';
