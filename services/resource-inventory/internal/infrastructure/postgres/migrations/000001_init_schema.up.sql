-- resources holds the TMF639 inventory resources: one per item of a completed resource order (the
-- port, VLAN id or ONT that Resource Allocation handed out). (resource_order_id, resource_order_item_id)
-- is unique: evt.resource.order.completed and .cancelled are delivered at least once, in any
-- order, and a redelivery must find the resource the first delivery created.
CREATE TABLE resources (
    id UUID PRIMARY KEY,
    resource_order_id UUID NOT NULL,
    resource_order_item_id VARCHAR(255) NOT NULL,
    external_id VARCHAR(255) NOT NULL DEFAULT '',
    pool_resource_id VARCHAR(255) NOT NULL DEFAULT '',
    name VARCHAR(255) NOT NULL,
    specification_id VARCHAR(255) NOT NULL DEFAULT '',
    state VARCHAR(50) NOT NULL,
    retired_at TIMESTAMP NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT idx_resources_order_item UNIQUE (resource_order_id, resource_order_item_id),
    CONSTRAINT resources_state_check CHECK (state IN ('reserved', 'installed', 'inService', 'retired')),
    CONSTRAINT resources_retired_check CHECK ((state = 'retired') = (retired_at IS NOT NULL))
);

CREATE INDEX idx_resources_state ON resources(state, created_at DESC);
CREATE INDEX idx_resources_specification ON resources(specification_id, created_at DESC);
