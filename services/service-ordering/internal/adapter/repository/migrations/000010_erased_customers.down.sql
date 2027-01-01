-- LOSSY: drops the tombstone ledger, so a late command of an erased customer would recreate a service order under the customer's id; the ledger is rebuilt only by running the erase again.
SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS erased_customers;
