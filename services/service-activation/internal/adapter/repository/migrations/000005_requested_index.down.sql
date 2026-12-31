-- Lossless: an index holds no data of its own.
SET LOCAL lock_timeout = '5s';

DROP INDEX IF EXISTS idx_deactivations_requested;
DROP INDEX IF EXISTS idx_activations_requested;
