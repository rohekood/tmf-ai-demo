-- LOSSY: the tombstone ledger (which customers were erased) is dropped with its rows; rolling back past this version needs a backup first, and a late booking for an erased customer would recreate data. Rollback means restore (MIGRATIONS.md s.4).
SET LOCAL lock_timeout = '5s';
DROP TABLE IF EXISTS erased_customers;
