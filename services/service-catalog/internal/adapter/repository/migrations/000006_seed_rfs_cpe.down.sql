-- Undoes only what the up added. The seeded link goes. The RFS_CPE specification goes only while
-- it is still exactly as the up seeded it and nothing else uses it: no other offering linked (a
-- link added after the seed would cascade away with it), no relationship from or to it. Otherwise
-- the specification stays: it was modified, extended or used after the seed (or was an operator's
-- own before it, the up being ON CONFLICT DO NOTHING), and deleting it would lose that data.
-- Nothing is published: the catalog emits no event for a migration, so the replica in order
-- decomposition (which consumes the offering links) is not told; see docs/ARCHITECTURE.md.
ALTER TABLE service_specifications DISABLE TRIGGER audit_trigger;
ALTER TABLE service_specification_offerings DISABLE TRIGGER audit_trigger;
DELETE FROM service_specification_offerings WHERE offering_id = 'PO_WIFI6_ROUTER' AND spec_id = 'RFS_CPE';
DELETE FROM service_specifications s
WHERE s.id = 'RFS_CPE'
  AND s.name = 'Customer Premises Equipment Service'
  AND s.description = 'Resource facing service: a device (CPE) shipped to the customer.'
  AND s.version = '1.0'
  AND s.spec_type = 'ResourceFacingServiceSpecification'
  AND s.lifecycle_status = 'Active'
  AND s.is_bundle = false
  AND s.characteristics = '[{"name":"DeviceModel","description":"Device model: Wifi 6 router","valueType":"string","configurable":true}]'::jsonb
  AND NOT EXISTS (SELECT 1 FROM service_specification_offerings o WHERE o.spec_id = s.id)
  AND NOT EXISTS (SELECT 1 FROM service_specification_relationships r WHERE r.source_id = s.id OR r.target_id = s.id);
ALTER TABLE service_specification_offerings ENABLE TRIGGER audit_trigger;
ALTER TABLE service_specifications ENABLE TRIGGER audit_trigger;
