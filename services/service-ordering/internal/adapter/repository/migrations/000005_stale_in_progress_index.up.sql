-- The fulfilment timeout monitor looks for orders that have been inProgress for a long time every
-- few seconds: a partial index keeps that scan on the few orders in progress, not on every order.
CREATE INDEX idx_service_orders_in_progress_started ON service_orders (started_at) WHERE state = 'inProgress';
