-- services holds the TMF638 service instances a customer owns, one per "add" item of a completed
-- service order. (service_order_id, service_order_item_id) is unique:
-- evt.service.order.state.changed is delivered at least once, and a redelivery must find the
-- services the first delivery created.
CREATE TABLE services (
    id UUID PRIMARY KEY,
    service_order_id UUID NOT NULL,
    service_order_item_id VARCHAR(255) NOT NULL,
    product_order_id VARCHAR(255) NOT NULL DEFAULT '',
    saga_id VARCHAR(255) NOT NULL DEFAULT '',
    customer_id VARCHAR(255) NOT NULL DEFAULT '',
    specification_id VARCHAR(255) NOT NULL DEFAULT '',
    state VARCHAR(50) NOT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT idx_services_order_item UNIQUE (service_order_id, service_order_item_id)
);

CREATE INDEX idx_services_customer ON services(customer_id, created_at DESC);
CREATE INDEX idx_services_state ON services(state, created_at DESC);
