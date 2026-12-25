-- The installation of a product order: the field work order (Appointment and Work Force Management,
-- evt.workorder.completed) that completed the visit, recorded beside the order's own state and its
-- fulfilment and never replacing them. Both columns are NULL until the visit is reported, then set
-- together; the first completed work order wins.
ALTER TABLE product_orders
    ADD COLUMN installation_work_order_id uuid,
    ADD COLUMN installation_completed_at timestamp with time zone,
    ADD CONSTRAINT product_orders_installation_all_or_none CHECK (
        (installation_work_order_id IS NULL) = (installation_completed_at IS NULL));
