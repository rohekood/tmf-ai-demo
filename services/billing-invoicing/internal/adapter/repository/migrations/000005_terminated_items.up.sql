-- The order items whose product ended (evt.order.management.termination.requested): a charge of one,
-- rated at or after terminated_at, is not billed. One row per (billing account, order, item): a
-- redelivered event, or a second end of the same item, keeps the first date.
CREATE TABLE terminated_items (
    billing_account_id   text NOT NULL,
    order_id             text NOT NULL,
    -- The item as Product Inventory names it (the order item id, or its position): Rating's
    -- charges carry the id, or "#<position>".
    item_key             text NOT NULL,
    terminated_at        timestamptz NOT NULL,
    termination_order_id text NOT NULL,
    created_at           timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (billing_account_id, order_id, item_key)
);

CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON terminated_items
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
