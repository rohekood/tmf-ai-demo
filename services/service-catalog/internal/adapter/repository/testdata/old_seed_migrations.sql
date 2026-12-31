-- Verbatim DML of the seeding migrations as they were before the seed moved out (git history of
-- services/service-catalog/internal/adapter/repository/migrations, 000002, 000005 and 000006). Test
-- fixture: the seed script must produce the rows this produces. Do not edit.
-- ===== 000002_seed_broadband_specs.up.sql =====
-- The broadband specifications of docs/ANALYSIS_BROADBAND.md s.3.2: the customer facing service
-- CFS_HSI and the resource facing service RFS_GPON that realises it. Idempotent.
INSERT INTO service_specifications
    (id, name, description, version, spec_type, lifecycle_status, is_bundle, characteristics, last_update)
VALUES
    ('RFS_GPON', 'GPON Port Service', 'Resource facing service: a port on a GPON optical line terminal.', '1.0',
     'ResourceFacingServiceSpecification', 'Active', false,
     '[{"name":"OltID","description":"Target Network Element","valueType":"string","configurable":true},
       {"name":"SlotPort","description":"Physical Port: 1/1/4","valueType":"string","configurable":true}]'::jsonb,
     now()),
    ('CFS_HSI', 'High Speed Internet CFS', 'Customer facing service: high speed internet access.', '1.0',
     'CustomerFacingServiceSpecification', 'Active', false,
     '[{"name":"ProfileID","description":"Radius Profile","valueType":"string","configurable":true},
       {"name":"VlanID","description":"C-VLAN tag","valueType":"string","configurable":true}]'::jsonb,
     now())
ON CONFLICT DO NOTHING;

INSERT INTO service_specification_relationships
    (source_id, position, target_id, name, relationship_type, role)
VALUES
    ('CFS_HSI', 0, 'RFS_GPON', 'realised by', 'dependency', 'RFS')
ON CONFLICT DO NOTHING;
-- ===== 000005_product_offering_links.up.sql (the seed INSERT and the CFS_HSI UPDATE) =====
-- Seed: the Fiber 1G bundle and its connectivity part are delivered by CFS_HSI.
INSERT INTO service_specification_offerings (offering_id, spec_id, position)
VALUES ('PO_FIBER_1G_BUNDLE', 'CFS_HSI', 0), ('PO_FIBER_SERVICE', 'CFS_HSI', 1)
ON CONFLICT DO NOTHING;

-- The matrix of docs/ANALYSIS_BROADBAND.md s.5.2 sets ProfileID, QoS and SiteID on CFS_HSI; the
-- seed (000002) declared ProfileID and VlanID only. Idempotent: a name already there is kept. Like
-- the seed it is not audited (the trigger is off for the statement).
ALTER TABLE service_specifications DISABLE TRIGGER audit_trigger;
UPDATE service_specifications
SET characteristics = characteristics || (
    SELECT COALESCE(jsonb_agg(c), '[]'::jsonb) FROM jsonb_array_elements(
        '[{"name":"QoS","description":"Quality of service class: BE","valueType":"string","configurable":true},
          {"name":"SiteID","description":"Installation site","valueType":"string","configurable":true}]'::jsonb) c
    WHERE NOT EXISTS (SELECT 1 FROM jsonb_array_elements(characteristics) e WHERE e->>'name' = c->>'name'))
WHERE id = 'CFS_HSI';
ALTER TABLE service_specifications ENABLE TRIGGER audit_trigger;
-- ===== 000006_seed_rfs_cpe.up.sql =====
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
