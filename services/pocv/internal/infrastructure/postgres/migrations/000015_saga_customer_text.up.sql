-- The customer link of a saga becomes text so an anonymised row can carry the erasure tombstone id
-- (erased-<uuid>, PERSONAL_DATA.md 4.4), which is not a uuid. Every uuid already stored keeps its
-- canonical text form. The two indexes serve the erase, which finds a customer's sagas by this
-- column and by the customer id on the cart snapshot (the checkout does not fill the column).
-- ALTER COLUMN TYPE rewrites the table under an exclusive lock and CREATE INDEX (not CONCURRENTLY,
-- which cannot run in golang-migrate's transaction) blocks writes while it builds; acceptable at the
-- table size of a saga table (one row per checkout). lock_timeout makes the migration fail fast (the
-- pod restarts and retries) instead of queueing behind a long transaction and stalling every replica.
SET LOCAL lock_timeout = '5s';

ALTER TABLE saga_instances ALTER COLUMN customer_id TYPE text USING customer_id::text;
CREATE INDEX IF NOT EXISTS idx_saga_instances_customer ON saga_instances (customer_id);
CREATE INDEX IF NOT EXISTS idx_saga_instances_payload_customer ON saga_instances ((payload->>'customerId'));
