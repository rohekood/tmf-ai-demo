-- TMF641 service orders: the order, with the items the order decomposition derived from a product
-- order, and its state machine.
CREATE TABLE service_orders (
    id                  uuid PRIMARY KEY,
    -- The requester's id of the order (the product order id): one service order per external id,
    -- so a repeated command stores nothing new.
    external_id         text NOT NULL,
    -- The product order, its checkout saga and its customer (opaque ids, may be empty).
    order_id            text NOT NULL DEFAULT '',
    saga_id             text NOT NULL DEFAULT '',
    customer_id         text NOT NULL DEFAULT '',
    state               text NOT NULL
        CONSTRAINT service_orders_state_check CHECK (state IN ('acknowledged', 'inProgress', 'completed', 'failed', 'cancelled')),
    reason              text NOT NULL DEFAULT '',
    cancellation_reason text NOT NULL DEFAULT '',
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now(),
    started_at          timestamptz,
    completed_at        timestamptz,
    cancelled_at        timestamptz,
    CONSTRAINT service_orders_external_id_key UNIQUE (external_id)
);
CREATE INDEX service_orders_created_idx ON service_orders (created_at DESC);
CREATE INDEX service_orders_state_idx ON service_orders (state, created_at DESC);
CREATE INDEX service_orders_order_id_idx ON service_orders (order_id) WHERE order_id <> '';

CREATE TABLE service_order_items (
    service_order_id    uuid NOT NULL REFERENCES service_orders (id),
    -- The id of the item inside its order, as the decomposition numbered it ('<product order item id>.<n>').
    item_id             text NOT NULL,
    position            integer NOT NULL,
    action              text NOT NULL
        CONSTRAINT service_order_items_action_check CHECK (action IN ('add')),
    product_order_item_id text NOT NULL DEFAULT '',
    offering_id         text NOT NULL DEFAULT '',
    specification_id    text NOT NULL,
    -- The @referredType of the specification: customer or resource facing ('' when not stated).
    specification_type  text NOT NULL DEFAULT '',
    -- [{name, value}] and [{type, itemId}].
    characteristics     jsonb NOT NULL DEFAULT '[]',
    relationships       jsonb NOT NULL DEFAULT '[]',
    state               text NOT NULL
        CONSTRAINT service_order_items_state_check CHECK (state IN ('acknowledged', 'inProgress', 'completed', 'failed', 'cancelled')),
    PRIMARY KEY (service_order_id, item_id)
);
