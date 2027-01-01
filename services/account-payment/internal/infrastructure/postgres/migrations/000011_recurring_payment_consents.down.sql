-- LOSSY: every stored consent (the proof of the customers' agreements) is deleted; restore from a backup first (MIGRATIONS.md s.4).
SET LOCAL lock_timeout = '5s';
DROP TABLE IF EXISTS recurring_payment_consents;
