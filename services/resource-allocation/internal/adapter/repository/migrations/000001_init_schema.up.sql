-- Resource catalog (TMF634), the pools of allocatable resources (TMF685) and the resource orders
-- (TMF652) that take a resource out of a pool and give it back.
CREATE TABLE resource_specifications (
    id            text PRIMARY KEY,
    name          text NOT NULL,
    resource_type text NOT NULL
        CONSTRAINT resource_specifications_type_check CHECK (resource_type IN ('port', 'vlan', 'ont')),
    description   text NOT NULL DEFAULT ''
);

-- Seed: the catalog entries of the resources a fibre access service (RFS_GPON) needs, one pool of each
-- (the catalog is the platform's; the stock of each pool is the inventory's).
INSERT INTO resource_specifications (id, name, resource_type, description) VALUES
    ('RS_PORT', 'OLT access port', 'port', 'A free PON port on the optical line terminal'),
    ('RS_VLAN', 'Service VLAN', 'vlan', 'A customer service VLAN id'),
    ('RS_ONT',  'Optical network terminal', 'ont', 'An ONT of the stock, by serial number');

CREATE TABLE resource_orders (
    id                  uuid PRIMARY KEY,
    -- The requester's id of the order (an RFS or service order item): one order per external id,
    -- so a repeated command allocates nothing new.
    external_id         text NOT NULL,
    state               text NOT NULL
        CONSTRAINT resource_orders_state_check CHECK (state IN ('completed', 'failed', 'cancelled')),
    reason              text NOT NULL DEFAULT '',
    cancellation_reason text NOT NULL DEFAULT '',
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now(),
    completed_at        timestamptz,
    cancelled_at        timestamptz,
    CONSTRAINT resource_orders_external_id_key UNIQUE (external_id)
);
CREATE INDEX resource_orders_created_idx ON resource_orders (created_at DESC);

-- One allocatable resource: a port, a VLAN id, an ONT. allocated_item_id is the order item that
-- holds it, NULL while it is free; seq orders the free resources (the oldest is handed out first).
CREATE TABLE pool_items (
    id                        uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    seq                       bigint GENERATED ALWAYS AS IDENTITY,
    resource_specification_id text NOT NULL REFERENCES resource_specifications (id),
    value                     text NOT NULL,
    allocated_item_id         uuid,
    allocated_at              timestamptz,
    CONSTRAINT pool_items_value_key UNIQUE (resource_specification_id, value),
    CONSTRAINT pool_items_allocation_check CHECK ((allocated_item_id IS NULL) = (allocated_at IS NULL))
);

-- The pools are the network inventory's (docs/interfaces/external/network-inventory.md): this table
-- is the stand-in inventory's stock, schema only, no seed. Migrations used to insert 8 ports
-- (OLT-01/1/1..8), 8 VLAN ids (100..107) and 8 ONTs (ONT-0001..0008) here; databases that ran them
-- keep those rows. The fixture stock is loaded by the stand-in when RESOURCE_STANDIN_SEED_POOLS=true
-- (an empty stock only), or added through the pool API.

CREATE TABLE resource_order_items (
    id                        uuid PRIMARY KEY,
    resource_order_id         uuid NOT NULL REFERENCES resource_orders (id),
    position                  integer NOT NULL,
    -- The requester's id of the item inside its order.
    item_id                   text NOT NULL,
    action                    text NOT NULL
        CONSTRAINT resource_order_items_action_check CHECK (action IN ('add')),
    resource_specification_id text NOT NULL REFERENCES resource_specifications (id),
    state                     text NOT NULL
        CONSTRAINT resource_order_items_state_check CHECK (state IN ('completed', 'failed', 'cancelled')),
    reason                    text NOT NULL DEFAULT '',
    -- The pool resource the item holds; kept once the item is cancelled, as history.
    pool_item_id              uuid REFERENCES pool_items (id),
    CONSTRAINT resource_order_items_item_key UNIQUE (resource_order_id, item_id)
);

ALTER TABLE pool_items ADD CONSTRAINT pool_items_allocated_item_fkey
    FOREIGN KEY (allocated_item_id) REFERENCES resource_order_items (id);

-- The double-allocation guards, whatever the number of replicas or concurrent requests: a pool
-- resource is held by at most one order item (a resource points at one item, and an item at one
-- resource), and at most one live (completed) item ever names a pool resource.
CREATE UNIQUE INDEX pool_items_allocated_item_key ON pool_items (allocated_item_id) WHERE allocated_item_id IS NOT NULL;
CREATE UNIQUE INDEX resource_order_items_live_pool_item_key ON resource_order_items (pool_item_id)
    WHERE state = 'completed' AND pool_item_id IS NOT NULL;

-- Allocation reads the first free resource of a specification.
CREATE INDEX pool_items_free_idx ON pool_items (resource_specification_id, seq) WHERE allocated_item_id IS NULL;
CREATE INDEX resource_order_items_order_idx ON resource_order_items (resource_order_id, position);
