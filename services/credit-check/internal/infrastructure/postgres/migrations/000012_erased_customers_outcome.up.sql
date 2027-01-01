-- The tombstone ledger keeps the outcome of the first erase of a customer (PERSONAL_DATA.md 4.5).
-- Without it a redelivery after a lost confirmation (the commit succeeded, the publish failed) derived
-- the outcome from the rows deleted in that run, which are none, and reported nothing_found for a
-- history the first delivery deleted. The outcome (erased, retained, nothing_found) is no personal
-- data. A ledger row written before this migration has no outcome (NULL): its redelivery derives the
-- outcome from the run, as before. Metadata-only change (nullable column without a default); the
-- statement is idempotent.

-- Fail fast instead of stalling every replica's startup behind a long transaction (MIGRATIONS.md s.3).
SET LOCAL lock_timeout = '5s';

ALTER TABLE erased_customers ADD COLUMN IF NOT EXISTS outcome text;

DO $chk$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'erased_customers_outcome_check' AND conrelid = 'erased_customers'::regclass) THEN
        ALTER TABLE erased_customers ADD CONSTRAINT erased_customers_outcome_check
            CHECK (outcome IN ('erased', 'retained', 'nothing_found'));
    END IF;
END
$chk$;
