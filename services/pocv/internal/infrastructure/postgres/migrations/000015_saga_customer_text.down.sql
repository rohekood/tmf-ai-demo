SET LOCAL lock_timeout = '5s';

DROP INDEX IF EXISTS idx_saga_instances_payload_customer;
DROP INDEX IF EXISTS idx_saga_instances_customer;
-- An anonymised row holds a tombstone id, which is not a uuid: its link is cleared so the column can
-- return to uuid (the anonymisation itself is not undone).
UPDATE saga_instances SET customer_id = NULL
    WHERE customer_id !~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$';
ALTER TABLE saga_instances ALTER COLUMN customer_id TYPE uuid USING customer_id::uuid;
