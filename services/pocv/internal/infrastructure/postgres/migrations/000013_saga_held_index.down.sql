-- Drops the HELD partial index (see the up file); no data change.
SET LOCAL lock_timeout = '5s';

DROP INDEX IF EXISTS idx_saga_instances_held;
