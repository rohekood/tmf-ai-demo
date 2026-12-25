-- The activations a service order asked Service Activation for: one per resource facing item,
-- created when the last resource order answered (docs: services/service-ordering/docs/ARCHITECTURE.md,
-- "Completion"). The order stays inProgress while any is requested.
CREATE TABLE activation_requests (
    -- The idempotency key of cmd.service.activation.create: the service order id and the item id.
    external_id        text PRIMARY KEY,
    service_order_id   uuid NOT NULL REFERENCES service_orders (id),
    item_id            text NOT NULL,
    saga_id            text NOT NULL DEFAULT '',
    specification_id   text NOT NULL,
    specification_type text NOT NULL DEFAULT '',
    -- cancelled: the order failed, timed out or was cancelled first; a later result is ignored.
    state              text NOT NULL
        CONSTRAINT activation_requests_state_check CHECK (state IN ('requested', 'completed', 'failed', 'cancelled')),
    -- Why the activation failed, as Service Activation stated it.
    reason             text NOT NULL DEFAULT '',
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT activation_requests_item_key UNIQUE (service_order_id, item_id),
    CONSTRAINT activation_requests_item_fkey FOREIGN KEY (service_order_id, item_id)
        REFERENCES service_order_items (service_order_id, item_id)
);

CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON activation_requests
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
