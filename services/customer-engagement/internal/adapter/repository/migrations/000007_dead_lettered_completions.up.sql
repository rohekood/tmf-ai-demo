-- Completed-order events the consumer gave up on (evt.order.management.completed dead-lettered to
-- q.customer.engagement.dlq): one row per order, kept with the reason so an operator can list them
-- and replay the order's points by order id. items is what the accrual needs (the cart's items,
-- prices and VAT rates); customer_id and items are personal data and go with the customer at
-- erasure (docs/architecture/PERSONAL_DATA.md 3.5). state moves to accrued when a replay (or an
-- accrual that already existed) settles the order; the row then stays as the record of the replay.
CREATE TABLE dead_lettered_completions (
    order_id uuid PRIMARY KEY,
    customer_id text NOT NULL,
    items jsonb,
    reason text NOT NULL CHECK (reason IN ('unclassified_customer', 'unknown_vat', 'customer_lookup_failed', 'invalid_event', 'other')),
    detail text NOT NULL DEFAULT '',
    state text NOT NULL DEFAULT 'dead_lettered' CHECK (state IN ('dead_lettered', 'accrued')),
    dead_lettered_at timestamp with time zone NOT NULL,
    replays integer NOT NULL DEFAULT 0,
    replayed_at timestamp with time zone
);
CREATE INDEX dead_lettered_completions_customer_idx ON dead_lettered_completions (customer_id);
CREATE INDEX dead_lettered_completions_listing_idx ON dead_lettered_completions (dead_lettered_at DESC, order_id);

CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON dead_lettered_completions
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
