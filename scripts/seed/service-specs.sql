-- Service catalog reference data: the broadband specifications of docs/ANALYSIS_BROADBAND.md s.3.2
-- and s.5.2. CFS_HSI (customer facing, High Speed Internet) is realised by RFS_GPON (a port on a GPON
-- optical line terminal); RFS_CPE (a device shipped to the customer) has no relationship and is
-- linked to the Wifi 6 router offering by scripts/seed/seed-catalog.sh. Order decomposition and
-- service ordering address the specifications by these ids, which the REST API cannot choose (it
-- always generates the id), so they are loaded here and not through the API.
--
-- Idempotent: every INSERT is ON CONFLICT DO NOTHING, so a re-run never overwrites a specification
-- an operator has edited, and a database that already holds the rows (the old seed migrations
-- 000002, 000005 and 000006 inserted the same ones) is left unchanged. It is one transaction:
-- all or nothing. The audit trigger stays on, so the rows are in the audit log under the login
-- that ran the script.
-- Run it with scripts/seed/seed-reference-data.sh service-specs (see scripts/seed/README.md).
BEGIN;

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
       {"name":"VlanID","description":"C-VLAN tag","valueType":"string","configurable":true},
       {"name":"QoS","description":"Quality of service class: BE","valueType":"string","configurable":true},
       {"name":"SiteID","description":"Installation site","valueType":"string","configurable":true}]'::jsonb,
     now()),
    ('RFS_CPE', 'Customer Premises Equipment Service', 'Resource facing service: a device (CPE) shipped to the customer.', '1.0',
     'ResourceFacingServiceSpecification', 'Active', false,
     '[{"name":"DeviceModel","description":"Device model: Wifi 6 router","valueType":"string","configurable":true}]'::jsonb,
     now())
ON CONFLICT DO NOTHING;

INSERT INTO service_specification_relationships
    (source_id, position, target_id, name, relationship_type, role)
VALUES
    ('CFS_HSI', 0, 'RFS_GPON', 'realised by', 'dependency', 'RFS')
ON CONFLICT DO NOTHING;

COMMIT;
