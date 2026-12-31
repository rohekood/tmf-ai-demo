-- LOSSY: drops the tombstone ledger, so a late evt.customer.created|updated of an erased customer
-- would recreate its tier; the ledger is rebuilt only by running the erase again.
SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS erased_customers;
