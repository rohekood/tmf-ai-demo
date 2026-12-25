-- The replica of the service catalog (TMF633 ServiceSpecification): the decomposition rules are
-- read from it, never from the catalog's REST API at decomposition time. Fed by the catalog's
-- evt.service.specification.* events and by one initial load.
CREATE TABLE catalog_service_specifications (
    id               text PRIMARY KEY,
    spec_type        text NOT NULL,
    lifecycle_status text NOT NULL DEFAULT '',
    -- The catalog's own lastUpdate (or the time of its delete): changes are applied in this order.
    last_update      timestamptz NOT NULL,
    -- Set by a delete event: the row is kept as a tombstone so an older update that arrives later
    -- cannot bring the specification back.
    deleted_at       timestamptz,
    dependencies     jsonb NOT NULL DEFAULT '[]'::jsonb,
    offerings        jsonb NOT NULL DEFAULT '[]'::jsonb,
    characteristics  jsonb NOT NULL DEFAULT '[]'::jsonb,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now()
);

-- At most one row: when the initial load of the replica completed. Orders are not decomposed
-- before it (every offering would look unmapped).
CREATE TABLE catalog_replica_state (
    singleton boolean PRIMARY KEY DEFAULT true CONSTRAINT catalog_replica_state_singleton CHECK (singleton),
    loaded_at timestamptz NOT NULL
);

CREATE TRIGGER audit_trigger_catalog_service_specifications AFTER INSERT OR UPDATE OR DELETE ON catalog_service_specifications FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
CREATE TRIGGER audit_trigger_catalog_replica_state AFTER INSERT OR UPDATE OR DELETE ON catalog_replica_state FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
