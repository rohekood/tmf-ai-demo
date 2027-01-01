-- LOSSY: drops the tombstone ledger, so a late order of an erased customer would be decomposed under the customer's id; the ledger is rebuilt only by running the erase again.
SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS erased_customers;
