-- The fulfilment of a product order: the state of its service order (Service Ordering,
-- evt.service.order.state.changed), recorded beside the order's own state and never replacing it.
-- All four columns are NULL until the first report, then set together.
ALTER TABLE product_orders
    ADD COLUMN fulfilment_service_order_id uuid,
    ADD COLUMN fulfilment_state text,
    ADD COLUMN fulfilment_reason text,
    ADD COLUMN fulfilment_at timestamp with time zone,
    ADD CONSTRAINT product_orders_fulfilment_all_or_none CHECK (
        (fulfilment_service_order_id IS NULL) = (fulfilment_state IS NULL)
        AND (fulfilment_state IS NULL) = (fulfilment_at IS NULL)),
    ADD CONSTRAINT product_orders_fulfilment_state_valid CHECK (
        fulfilment_state IS NULL
        OR fulfilment_state IN ('acknowledged', 'inProgress', 'completed', 'failed', 'cancelled'));
