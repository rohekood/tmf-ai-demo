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
