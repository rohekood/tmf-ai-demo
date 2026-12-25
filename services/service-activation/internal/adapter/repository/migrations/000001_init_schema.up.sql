-- One activation per RFS item of a service order: the command, the outcome of the network
-- configuration and of the post-activation test, and the state the result event reports.
-- external_id is the idempotency key of the command (<service order id>:<item id>), so a
-- redelivered command finds the activation the first delivery stored.
CREATE TABLE activations (
    id                 UUID PRIMARY KEY,
    external_id        VARCHAR(128) NOT NULL,
    service_order_id   VARCHAR(128) NOT NULL,
    item_id            VARCHAR(128) NOT NULL,
    saga_id            VARCHAR(128) NOT NULL DEFAULT '',
    specification_id   VARCHAR(128) NOT NULL,
    specification_type VARCHAR(64) NOT NULL DEFAULT '',
    characteristics    JSONB NOT NULL DEFAULT '[]',
    state              VARCHAR(20) NOT NULL CHECK (state IN ('requested', 'completed', 'failed')),
    reason             VARCHAR(256) NOT NULL DEFAULT '',
    -- What the network answered to the configuration (its reference to it); empty until applied.
    configuration_ref  VARCHAR(256) NOT NULL DEFAULT '',
    -- The post-activation service test: empty until it ran.
    test_result        VARCHAR(20) NOT NULL DEFAULT '' CHECK (test_result IN ('', 'passed', 'failed')),
    test_detail        VARCHAR(512) NOT NULL DEFAULT '',
    -- The configuration was taken back after a failed test.
    rolled_back        BOOLEAN NOT NULL DEFAULT FALSE,
    created_at         TIMESTAMP WITH TIME ZONE NOT NULL,
    completed_at       TIMESTAMP WITH TIME ZONE,
    updated_at         TIMESTAMP WITH TIME ZONE NOT NULL,
    CONSTRAINT uq_activations_external_id UNIQUE (external_id)
);

CREATE INDEX idx_activations_service_order ON activations (service_order_id, created_at);
CREATE INDEX idx_activations_state ON activations (state, created_at DESC);
