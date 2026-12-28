-- One deactivation per RFS item of a service order of delete items: the command to take down the
-- configuration an activation applied, and its outcome. external_id is the idempotency key of the
-- command (<service order id>:<item id>), so a redelivered command finds the row the first delivery stored.
CREATE TABLE deactivations (
    id                     UUID PRIMARY KEY,
    external_id            VARCHAR(128) NOT NULL,
    service_order_id       VARCHAR(128) NOT NULL,
    item_id                VARCHAR(128) NOT NULL,
    saga_id                VARCHAR(128) NOT NULL DEFAULT '',
    -- The external id of the activation whose configuration is taken down.
    activation_external_id VARCHAR(128) NOT NULL,
    specification_id       VARCHAR(128) NOT NULL,
    state                  VARCHAR(20) NOT NULL CHECK (state IN ('requested', 'completed', 'failed')),
    reason                 VARCHAR(256) NOT NULL DEFAULT '',
    -- The network reference of the configuration that was taken down.
    configuration_ref      VARCHAR(256) NOT NULL DEFAULT '',
    created_at             TIMESTAMP WITH TIME ZONE NOT NULL,
    completed_at           TIMESTAMP WITH TIME ZONE,
    updated_at             TIMESTAMP WITH TIME ZONE NOT NULL,
    CONSTRAINT uq_deactivations_external_id UNIQUE (external_id)
);

CREATE INDEX idx_deactivations_service_order ON deactivations (service_order_id, created_at);

CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON deactivations
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
