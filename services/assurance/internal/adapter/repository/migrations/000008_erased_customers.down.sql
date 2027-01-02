-- LOSSY: the tombstone ledger (which customers were erased) is dropped with its rows; rolling back past this version needs a backup first, and a late ticket for an erased customer would recreate data. Rollback means restore (MIGRATIONS.md s.4).
-- Fail fast instead of stalling a replica's startup behind a long transaction (MIGRATIONS.md s.3).
SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS erased_customers;
