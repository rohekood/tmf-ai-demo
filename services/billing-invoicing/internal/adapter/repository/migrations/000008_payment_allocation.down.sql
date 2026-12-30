-- Lossy: the record of which payment paid which bill, and of which saga paid which order, goes.
ALTER TABLE bills DROP COLUMN IF EXISTS paid_minor;
DROP TABLE IF EXISTS payment_allocations;
DROP TABLE IF EXISTS order_sagas;
