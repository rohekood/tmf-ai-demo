-- LOSSY: drops the recorded installations and the waiting marks; an order waiting for its installation is no longer gated (it completes with the next activation result or stays inProgress), and a visit recorded before the down is lost.
SET LOCAL lock_timeout = '5s';

DROP INDEX IF EXISTS idx_service_orders_awaiting_installation;
ALTER TABLE service_orders DROP COLUMN IF EXISTS installation_wait_since;
DROP TABLE IF EXISTS installations;
