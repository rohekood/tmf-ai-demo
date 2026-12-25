-- The resource orders a service order asked Resource Allocation for: one per resource facing item
-- that needs resources (docs: services/service-ordering/docs/ARCHITECTURE.md s.9).
CREATE TABLE resource_requests (
    -- The idempotency key of the resource order (cmd.resource.order.create externalId): the
    -- service order id and the item id.
    external_id      text PRIMARY KEY,
    service_order_id uuid NOT NULL REFERENCES service_orders (id),
    item_id          text NOT NULL,
    -- The resource specifications the order asks one resource of each for (a json array of ids).
    specifications   jsonb NOT NULL,
    state            text NOT NULL
        CONSTRAINT resource_requests_state_check CHECK (state IN ('requested', 'completed', 'failed', 'released')),
    -- Why the resource order failed, as Resource Allocation stated it.
    reason           text NOT NULL DEFAULT '',
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT resource_requests_item_key UNIQUE (service_order_id, item_id),
    CONSTRAINT resource_requests_item_fkey FOREIGN KEY (service_order_id, item_id)
        REFERENCES service_order_items (service_order_id, item_id)
);

CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON resource_requests
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
