-- The resource facing service that realises a Device offering (docs/ANALYSIS_BROADBAND.md s.5.2
-- step 4, the Wifi 6 router): RFS_CPE, linked straight to the offering PO_WIFI6_ROUTER. An RFS linked
-- to an offering decomposes to a single service order item (order decomposition needs no code for
-- it). Idempotent: both inserts are ON CONFLICT DO NOTHING, so the up never overwrites an existing
-- RFS_CPE (an admin-edited one keeps its edits; only a missing link is put back). The down's as-seeded
-- comparison ignores last_update on purpose: the up sets it to now(), so it is content only. Like the
-- other seeds it is not audited (the triggers are off for the statements).
ALTER TABLE service_specifications DISABLE TRIGGER audit_trigger;
ALTER TABLE service_specification_offerings DISABLE TRIGGER audit_trigger;

INSERT INTO service_specifications
    (id, name, description, version, spec_type, lifecycle_status, is_bundle, characteristics, last_update)
VALUES
    ('RFS_CPE', 'Customer Premises Equipment Service', 'Resource facing service: a device (CPE) shipped to the customer.', '1.0',
     'ResourceFacingServiceSpecification', 'Active', false,
     '[{"name":"DeviceModel","description":"Device model: Wifi 6 router","valueType":"string","configurable":true}]'::jsonb,
     now())
ON CONFLICT DO NOTHING;

INSERT INTO service_specification_offerings (offering_id, spec_id, position)
VALUES ('PO_WIFI6_ROUTER', 'RFS_CPE', 0)
ON CONFLICT DO NOTHING;

ALTER TABLE service_specification_offerings ENABLE TRIGGER audit_trigger;
ALTER TABLE service_specifications ENABLE TRIGGER audit_trigger;
