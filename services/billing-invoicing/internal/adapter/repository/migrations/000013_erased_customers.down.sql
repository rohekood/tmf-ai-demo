-- LOSSY: drops the tombstone ledger; it is rebuilt only by running the erase again.
SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS erased_customers;
