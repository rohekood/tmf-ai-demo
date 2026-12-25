DROP INDEX IF EXISTS idx_resources_external_id;
DROP TRIGGER IF EXISTS audit_trigger_service_activations ON service_activations;
DROP TABLE IF EXISTS service_activations;
