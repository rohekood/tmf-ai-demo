-- LOSSY: the tombstone ledger (which persons were erased) is dropped with its rows; rolling back past this version needs a backup first, and a late command or event of an erased party would recreate data. Rollback means restore (MIGRATIONS.md s.4).
DROP TABLE IF EXISTS erased_customers;
