-- service_activations records the evt.service.activation.completed events seen, one row per
-- activation externalId (<service order id>:<item id>, the externalId of the item's resource
-- order, kept on resources.external_id). The activation and the completion of the resource order
-- arrive on different queues in no fixed order: a completion that arrives after its activation
-- records its resources already in service, so the marker outlives the resources.
CREATE TABLE service_activations (
    external_id VARCHAR(255) PRIMARY KEY,
    completed_at TIMESTAMP NOT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TRIGGER audit_trigger_service_activations AFTER INSERT OR UPDATE OR DELETE ON service_activations FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();

CREATE INDEX idx_resources_external_id ON resources(external_id);
